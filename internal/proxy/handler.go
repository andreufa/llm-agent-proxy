package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/config"
	"llm.agent.proxy/internal/token"
)

type streamStats struct {
	token.Usage
	ToolCalls []token.ToolCall
}

// chatRequest — разобранное тело запроса; парсится один раз за запрос.
type chatRequest struct {
	Model    string            `json:"model"`
	Stream   bool              `json:"stream"`
	Messages []json.RawMessage `json:"messages"`
}

var conv = newCorrelator()

// newUpstreamClient — общий http-клиент для проксирования. Общий Timeout
// не ставим (стриминг может длиться минуты), ограничиваем только ожидание
// заголовков апстрима.
func newUpstreamClient(cfg *config.Config) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = cfg.ResponseHeaderTimeout
	return &http.Client{Transport: transport}
}

func NewHandler(cfg *config.Config) http.HandlerFunc {
	// Клиент живёт столько же, сколько сервер: пул соединений, keep-alive.
	// Общий Timeout НЕ ставим — стриминг может длиться минуты; ограничиваем
	// только ожидание заголовков апстрима.
	client := newUpstreamClient(cfg)

	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		body, err := io.ReadAll(io.LimitReader(r.Body, (10<<20)+1))
		if err != nil {
			http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		defer r.Body.Close()

		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()

		// Один разбор тела: модель, флаг стрима и сообщения.
		var req chatRequest
		_ = json.Unmarshal(body, &req)
		model := req.Model
		if model == "" {
			model = cfg.Model
		}
		log.Printf("request: model=%s stream=%v (%d bytes)", model, req.Stream, len(body))

		// Диагностика: где текущий запрос расходится с предыдущим (любой сессии).
		if prevLen, idx, ok := diffLastRequest(body); ok {
			if idx >= len(body) || idx >= prevLen {
				log.Printf("[xdiff] prefix identical prev=%d cur=%d (+%d bytes)", prevLen, len(body), len(body)-prevLen)
			} else {
				lo := idx - 80
				if lo < 0 {
					lo = 0
				}
				hi := idx + 120
				if hi > len(body) {
					hi = len(body)
				}
				log.Printf("[xdiff] divergence_at=%d prev=%d cur=%d ctx=%q", idx, prevLen, len(body), string(body[lo:hi]))
			}
		}

		// Диагностика: какое сообщение расходится после канонизации.
		if mi, prevRaw, curRaw, ok := diffCanonicalMessages(req.Messages); ok {
			cp := canonicalMessage(prevRaw)
			cc := canonicalMessage(curRaw)
			off := firstDiffByte(cp, cc)
			lo := off - 120
			if lo < 0 {
				lo = 0
			}
			hi := off + 180
			if hi > len(cc) {
				hi = len(cc)
			}
			log.Printf("[xdiff-msg] canonical divergence at message %d/%d\n  canon_prev=%s\n  canon_cur =%s\n  diff_ctx=%q",
				mi, len(req.Messages), truncate(string(cp), 700), truncate(string(cc), 700), string(cc[lo:hi]))
		}

		// Склейка последовательных вызовов одного разговора: история
		// следующего запроса содержит историю предыдущего, ищем префикс.
		info, prefixLen, known := conv.findParent(req.Messages)
		log.Printf("[prefix-check] session=%s step=%d known=%v prefixLen=%d parentSpanID=%s",
			info.session, info.step+1, known, prefixLen, info.parent.SpanID().String())

		startCtx := reqCtx
		if known {
			// Продолжаем трейс прошлого вызова: все спаны лягут в одну ветку.
			startCtx = trace.ContextWithSpanContext(reqCtx, info.parent)
		}

		// Спан на весь запрос. Имена атрибутов — OpenInference,
		// их Phoenix показывает в панели LLM-спанов.
		ctx, span := tracer.Start(startCtx, "chat.completions",
			trace.WithAttributes(
				attribute.String("llm.model_name", model),
				attribute.Bool("llm.is_stream", req.Stream),
			),
		)
		defer span.End()
		if sc := span.SpanContext(); sc.HasTraceID() {
			traceID := sc.TraceID().String()
			if err := os.WriteFile(cfg.TraceIDFile, []byte(traceID), 0644); err != nil {
				log.Printf("failed to write trace_id to %s: %v", cfg.TraceIDFile, err)
			}
		}

		// session.id: у корня — свой trace id, у детей — унаследованный.
		// Phoenix сгруппирует все трейсы разговора на вкладке Sessions.
		sessionID := info.session
		if sessionID == "" {
			sessionID = span.SpanContext().TraceID().String()
		}
		span.SetAttributes(
			attribute.String("session.id", sessionID),
			attribute.Int("agent.step", info.step+1),
		)
		conv.store(req.Messages, span.SpanContext(), sessionID, info.step+1)
		// Побайтовый дифф с телом прошлого запроса этой сессии:
		// показывает, ГДЕ именно история перестала совпадать байт в байт.
		d := diffBodies(sessionID, body)
		if d.First {
			log.Printf("[byte-diff] session=%s first request", sessionID)
		} else {
			log.Printf("[byte-diff] session=%s divergence_at=%d prev_len=%d context=%q",
				sessionID, d.Diverged, d.PrevLen, d.Context)

			span.SetAttributes(
				attribute.Int("agent.prefix_divergence_at", d.Diverged),
				attribute.Int("agent.prefix_prev_len", d.PrevLen),
				attribute.String("agent.prefix_divergence_context", truncate(d.Context, 200)),
			)
			span.AddEvent("llm.prefix_divergence", trace.WithAttributes(
				attribute.Int("offset", d.Diverged),
				attribute.String("context", truncate(d.Context, 4096)),
			))
		}
		// Tool-ответы из истории: результат прошлого вызова приходит
		// следующим ходом. Рисуем событие на текущем спане — оно попадёт
		// в тот же трейс, что и исходный llm.tool_call. Только новые
		// сообщения после найденного префикса; для нового корня — ничего.
		if known {
			newMsgs := req.Messages[prefixLen:]
			callsByID := parseToolCallsByID(newMsgs)
			var rejected []token.ToolCall
			for _, tr := range parseToolResponses(newMsgs) {
				attrs := []attribute.KeyValue{
					attribute.String("tool.call_id", tr.CallID),
					attribute.String("tool.result", truncate(tr.Content, 4096)),
				}
				name, ok := conv.toolName(tr.CallID)
				if ok {
					attrs = append(attrs, attribute.String("tool.name", name))
				}
				// Маркеры считаются по полному содержимому, а не по обрезке.
				markers := toolResultMarkers(name, tr.Content)
				attrs = append(attrs, markers...)
				span.AddEvent("llm.tool_result", trace.WithAttributes(attrs...))
				// Дублируем маркеры на спан: фильтры Phoenix работают
				// по атрибутам спанов, а не событий.
				if len(markers) > 0 {
					span.SetAttributes(markers...)
				}
				// Отвергнутые аргументы: связываем ошибку инструмента
				// с исходным вызовом и помечаем его подозрительным.
				if hasInvalidInput(tr.Content) {
					if tc, ok := callsByID[tr.CallID]; ok {
						rejected = append(rejected, tc)
					}
				}
			}
			if len(rejected) > 0 {
				annotateSuspiciousToolCalls(span, rejected)
			}
		}

		upstreamURL := cfg.UpstreamURL + r.URL.Path
		if r.URL.RawQuery != "" {
			upstreamURL += "?" + r.URL.RawQuery
		}
		reqUp, err := http.NewRequestWithContext(ctx, r.Method, upstreamURL, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "build request: "+err.Error(), http.StatusInternalServerError)
			return
		}

		reqUp.Header.Set("Content-Type", "application/json")
		reqUp.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		reqUp.Header.Set("Accept", r.Header.Get("Accept"))

		resp, err := client.Do(reqUp)
		if err != nil {
			if r.Context().Err() != nil {
				log.Printf("client disconnected, upstream request aborted")
				return
			}
			log.Printf("upstream error: %v", err)
			http.Error(w, "upstream unreachable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		copyHeaders(w.Header(), resp.Header)

		if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
			streamResponse(ctx, w, resp, cancel, start, cfg.FixBareGlob)
			return
		}

		// Не-стрим: ответ целиком. Читаем до отдачи заголовков, чтобы
		// починка не разошлась с Content-Length.
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			log.Printf("read non-stream response: %v", err)
			return
		}
		respBody = fixNonStreamToolCalls(span, respBody, cfg.FixBareGlob)
		w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
		w.WriteHeader(resp.StatusCode)
		if _, err := w.Write(respBody); err != nil {
			log.Printf("write non-stream response: %v", err)
		}
	}
}

// streamResponse отдаёт SSE-поток агенту по мере поступления чанков.
// cancel вызывается, если клиент ушёл — апстрим перестаёт генерировать.
func streamResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc, start time.Time, fixBareGlob bool) {
	span := trace.SpanFromContext(ctx)

	// Стрим может менять длину (починка tool_calls), поэтому Content-Length
	// от апстрима непригоден — отдаём chunked, как и положено SSE.
	w.Header().Del("Content-Length")
	w.WriteHeader(resp.StatusCode)

	// Без Flusher ответ не пойдёт по SSE, но мы всё равно отдаём его целиком.
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		log.Printf("streaming not supported by ResponseWriter: flush disabled")
	}

	pr, pw := io.Pipe()
	statsCh := make(chan streamStats, 1)
	go func() {
		collector := token.NewToolCallCollector()
		usage, err := token.CountSSE(pr, collector)
		// Читатель больше не нужен: закрываем, чтобы незакрытый писатель
		// не заблокировал цикл, если апстрим шлёт байты после [DONE].
		pr.Close()
		log.Printf("tokens: prompt=%d completion=%d total=%d estimated=%v finish=%s chunks=%d tool_calls=%d err=%v",
			usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
			usage.Estimated, usage.FinishReason, usage.Chunks, len(collector.Calls()), err)
		statsCh <- streamStats{Usage: usage, ToolCalls: collector.Calls()}
	}()

	// stats (pw) получает исходный поток — токены и событие llm.tool_call
	// отражают то, что реально сгенерила модель. client (w) получает поток
	// с починенными голыми glob в tool_calls.
	fixer := newSSEFixer(w, pw, flusher, span, fixBareGlob, start)
	ttft, err := fixer.Run(resp.Body)

	if err != nil {
		if errors.Is(err, errClientWrite) {
			log.Printf("write to client: %v", err)
			cancel() // рвём апстрим — токены больше не сжигаем
		} else if errors.Is(err, context.Canceled) {
			log.Printf("client disconnected, stream stopped")
		} else {
			log.Printf("read upstream: %v", err)
		}
		pw.CloseWithError(err)
		applyUsage(span, statsCh, ttft)
		return
	}

	pw.Close() // корректное завершение
	applyUsage(span, statsCh, ttft)
}

// hopByHop — заголовки, описывающие само соединение; их нельзя пробрасывать насквозь.
var hopByHop = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"TE":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		if hopByHop[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
	// Заголовки, перечисленные в Connection, тоже hop-by-hop.
	for _, value := range src.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				dst.Del(name)
			}
		}
	}
}
