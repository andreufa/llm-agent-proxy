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

var tracer = otel.Tracer("llm.agent.proxy")
var conv = newCorrelator()

func NewHandler(cfg *config.Config) http.HandlerFunc {
	// Клиент живёт столько же, сколько сервер: пул соединений, keep-alive.
	// Timeout НЕ ставим — стриминг может длиться минуты.
	client := &http.Client{}

	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20))
		if err != nil {
			http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		defer r.Body.Close()
		logRequest(body)

		// cancel оборывает запрос к апстриму, если клиент отвалился —
		// без него модель продолжила бы генерировать впустую.
		reqCtx, cancel := context.WithCancel(r.Context())
		defer cancel()

		// Склейка последовательных вызовов одного разговора: история
		// следующего запроса содержит историю предыдущего, ищем префикс.
		var req struct {
			Messages []json.RawMessage `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)

		info, known := conv.findParent(req.Messages)
		startCtx := reqCtx
		if known {
			// Продолжаем трейс прошлого вызова: все спаны лягут в одну ветку.
			startCtx = trace.ContextWithSpanContext(reqCtx, info.parent)
		}

		// Спан на весь запрос. Имена атрибутов — OpenInference,
		// их Phoenix показывает в панели LLM-спанов.
		stream := isStream(body)
		ctx, span := tracer.Start(startCtx, "chat.completions",
			trace.WithAttributes(
				attribute.String("llm.model_name", cfg.Model),
				attribute.Bool("llm.is_stream", stream),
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
		// Tool-ответы из истории: результат прошлого вызова приходит
		// следующим ходом. Рисуем событие на текущем спане — оно попадёт
		// в тот же трейс, что и исходный llm.tool_call.
		for _, tr := range parseToolResponses(req.Messages) {
			attrs := []attribute.KeyValue{
				attribute.String("tool.call_id", tr.CallID),
				attribute.String("tool.result", truncate(tr.Content, 4096)),
			}
			name, ok := conv.toolName(tr.CallID)
			if ok {
				attrs = append(attrs, attribute.String("tool.name", name))
			}
			// Маркеры считаются по полному содержимому, а не по обрезке.
			attrs = append(attrs, toolResultMarkers(name, tr.Content)...)
			span.AddEvent("llm.tool_result", trace.WithAttributes(attrs...))
		}

		upstreamURL := cfg.UpstreamURL + r.URL.Path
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
			streamResponse(ctx, w, resp, cancel)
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
func streamResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc) {
	span := trace.SpanFromContext(ctx)

	w.WriteHeader(resp.StatusCode)

	flusher, ok := w.(http.Flusher)
	if !ok {
		log.Printf("streaming not supported by ResponseWriter")
		return
	}

	pr, pw := io.Pipe()
	statsCh := make(chan streamStats, 1)
	go func() {
		collector := token.NewToolCallCollector()
		usage, err := token.CountSSE(pr, collector)
		log.Printf("tokens: prompt=%d completion=%d total=%d estimated=%v finish=%s chunks=%d tool_calls=%d err=%v",
			usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
			usage.Estimated, usage.FinishReason, usage.Chunks, len(collector.Calls()), err)
		statsCh <- streamStats{Usage: usage, ToolCalls: collector.Calls()}
	}()

	mw := io.MultiWriter(w, pw)
	buf := make([]byte, 4096)
	start := time.Now()
	var ttft time.Duration

	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := mw.Write(buf[:n]); werr != nil {
				log.Printf("write to client: %v", werr)
				cancel() // рвём апстрим — токены больше не сжигаем
				pw.CloseWithError(werr)
				applyUsage(span, statsCh, ttft)
				return
			}
			if ttft == 0 {
				ttft = time.Since(start)
			}
			flusher.Flush()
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
		// — конец вставки —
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

func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

// logRequest печатает модель и флаг стрима, не сваливая в лог весь промпт.
func logRequest(body []byte) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		log.Printf("request: %d bytes (не JSON)", len(body))
		return
	}
	model, _ := m["model"].(string)
	stream, _ := m["stream"].(bool)
	log.Printf("request: model=%s stream=%v (%d bytes)", model, stream, len(body))
}

func isStream(body []byte) bool {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return false
	}
	stream, _ := m["stream"].(bool)
	return stream
}
