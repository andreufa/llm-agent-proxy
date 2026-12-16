package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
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

var tracer = otel.Tracer("llm.agent.proxy")
var conv = newCorrelator()

func NewHandler(cfg *config.Config) http.HandlerFunc {
	// Клиент живёт столько же, сколько сервер: пул соединений, keep-alive.
	// Общий Timeout НЕ ставим — стриминг может длиться минуты; ограничиваем
	// только ожидание заголовков апстрима.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = cfg.ResponseHeaderTimeout
	client := &http.Client{Transport: transport}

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
			for _, tr := range parseToolResponses(req.Messages[prefixLen:]) {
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
			streamResponse(ctx, w, resp, cancel, start)
			return
		}

		w.WriteHeader(resp.StatusCode)
		if _, err := io.Copy(w, resp.Body); err != nil {
			log.Printf("copy response: %v", err)
		}
	}
}

// streamResponse отдаёт SSE-поток агенту по мере поступления чанков.
// cancel вызывается, если клиент ушёл — апстрим перестаёт генерировать.
func streamResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc, start time.Time) {
	span := trace.SpanFromContext(ctx)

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

	tee := io.MultiWriter(w, pw)
	buf := make([]byte, 4096)
	var ttft time.Duration

	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := tee.Write(buf[:n]); werr != nil {
				if errors.Is(werr, io.ErrClosedPipe) {
					// Анализ завершён: читатель пайпа закрыт. Продолжаем
					// писать только клиенту, не блокируясь на пайпе.
					tee = w
				} else {
					log.Printf("write to client: %v", werr)
					cancel() // рвём апстрим — токены больше не сжигаем
					pw.CloseWithError(werr)
					applyUsage(span, statsCh, ttft)
					return
				}
			}
			if ttft == 0 {
				ttft = time.Since(start)
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err == io.EOF {
			pw.Close() // корректное завершение
			applyUsage(span, statsCh, ttft)
			return
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				log.Printf("upstream stream aborted (client gone)")
			} else {
				log.Printf("read upstream: %v", err)
			}
			pw.CloseWithError(err)
			applyUsage(span, statsCh, ttft)
			return
		}
	}
}

// applyUsage дожидается счётчика токенов (недолго) и вешает атрибуты на спан.
func applyUsage(span trace.Span, statsCh <-chan streamStats, ttft time.Duration) {
	if ttft > 0 {
		span.SetAttributes(attribute.Int("llm.ttft_ms", int(ttft.Milliseconds())))
	}
	select {
	case s := <-statsCh:
		conv.recordToolCalls(s.ToolCalls)
		for _, tc := range s.ToolCalls {
			span.AddEvent("llm.tool_call", trace.WithAttributes(
				attribute.String("tool.name", tc.Name),
				attribute.String("tool.arguments", tc.Arguments),
				attribute.String("tool.call_id", tc.ID),
			))

			if tc.Name == "tool_search" {
				span.SetAttributes(attribute.Bool("agent.tool_search", true),
					attribute.String("agent.tool_search.query", tc.Arguments),
				)
			}
		}
		if len(s.ToolCalls) > 0 {
			names := make([]string, len(s.ToolCalls))
			for i, tc := range s.ToolCalls {
				names[i] = tc.Name
			}
			span.SetAttributes(attribute.StringSlice("llm.tools.invoked", names))
		}
		span.SetAttributes(
			attribute.Int("llm.token_count.prompt", s.PromptTokens),
			attribute.Int("llm.token_count.completion", s.CompletionTokens),
			attribute.Int("llm.token_count.total", s.TotalTokens),
			attribute.Int("llm.token_count.cache_hit", s.PromptCacheHitTokens),
			attribute.Int("llm.token_count.cache_miss", s.PromptCacheMissTokens),
			attribute.Bool("llm.token_count.estimated", s.Estimated),
			attribute.String("llm.finish_reason", s.FinishReason),
			attribute.Int("llm.chunks", s.Chunks),
		)
		if s.PromptTokens > 0 {
			span.SetAttributes(attribute.Int("llm.token_count.cache_hit_pct",
				s.PromptCacheHitTokens*100/s.PromptTokens))
		}
	case <-time.After(2 * time.Second):
	}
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

// firstDiffByte возвращает индекс первого различающегося байта.
// Если тела совпали по всей длине короткого — возвращает длину короткого.
func firstDiffByte(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// lastBodies — тело последнего запроса каждой сессии, чтобы следующий
// ход можно было сравнить побайтово. Капа по размеру, чтобы карта не текла.
var (
	lastBodyMu sync.Mutex
	lastBodies = map[string][]byte{}
)

// prefixDiff — результат побайтового сравнения с прошлым телом сессии.
type prefixDiff struct {
	First    bool   // это первый запрос сессии — сравнивать не с чем
	Diverged int    // смещение первого различия
	PrevLen  int    // длина прошлого тела
	Context  string // кусок вокруг расхождения
}

func diffBodies(session string, body []byte) prefixDiff {
	lastBodyMu.Lock()
	prev, ok := lastBodies[session]
	lastBodies[session] = body
	if len(lastBodies) > 64 {
		lastBodies = make(map[string][]byte)
	}
	lastBodyMu.Unlock()

	if !ok {
		return prefixDiff{First: true}
	}

	off := firstDiffByte(prev, body)
	lo := off - 80
	if lo < 0 {
		lo = 0
	}
	hi := off + 120
	if hi > len(body) {
		hi = len(body)
	}
	return prefixDiff{
		Diverged: off,
		PrevLen:  len(prev),
		Context:  string(body[lo:hi]),
	}
}
