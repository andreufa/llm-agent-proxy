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
	"llm.agent.proxy/internal/diag"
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

		// ОДИН разбор тела: теперь с явной обработкой ошибки.
		var req chatRequest
		if err := json.Unmarshal(body, &req); err != nil {
			log.Printf("json unmarshal error: %v, body size=%d bytes", err, len(body))
			http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}

		model := req.Model
		if model == "" {
			model = cfg.Model
		}
		log.Printf("request: model=%s stream=%v (%d bytes)", model, req.Stream, len(body))

		// Диагностика: где текущий запрос расходится с предыдущим (любой сессии).
		if prevLen, idx, ok := diag.DiffLastRequest(body); ok {
			diag.LogXDiff(prevLen, idx, len(body), diag.ContextAround(body, idx))
		}

		// Диагностика: какое сообщение расходится после канонизации.
		if mi, prevRaw, curRaw, ok := diffCanonicalMessages(req.Messages); ok {
			diag.LogCanonicalDiff(mi, len(req.Messages), canonicalMessage(prevRaw), canonicalMessage(curRaw))
		}

		// Склейка последовательных вызовов одного разговора: история
		info, prefixLen, known := conv.findParent(req.Messages)
		diag.LogPrefixCheck(info.session, info.step+1, known, prefixLen, info.parent.SpanID().String())

		startCtx := reqCtx
		if known {
			startCtx = trace.ContextWithSpanContext(reqCtx, info.parent)
		}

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

		sessionID := info.session
		if sessionID == "" {
			sessionID = span.SpanContext().TraceID().String()
		}
		span.SetAttributes(
			attribute.String("session.id", sessionID),
			attribute.Int("agent.step", info.step+1),
		)
		conv.store(req.Messages, span.SpanContext(), sessionID, info.step+1)

		d := diag.DiffBodies(sessionID, body)
		diag.LogByteDiff(sessionID, d.First, d.Diverged, d.PrevLen, d.Context)
		if !d.First {
			span.SetAttributes(
				attribute.Int("agent.prefix_divergence_at", d.Diverged),
				attribute.Int("agent.prefix_prev_len", d.PrevLen),
				attribute.String("agent.prefix_divergence_context", diag.Truncate(d.Context, 200)),
			)
			span.AddEvent("llm.prefix_divergence", trace.WithAttributes(
				attribute.Int("offset", d.Diverged),
				attribute.String("context", diag.Truncate(d.Context, 4096)),
			))
		}

		// Tool-ответы из истории: аннотации вынесены в annotateToolResults.
		if known {
			annotateToolResults(span, req.Messages[prefixLen:], conv)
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

// annotateToolResults аннотирует спан событиями llm.tool_result и маркерами
func annotateToolResults(span trace.Span, msgs []json.RawMessage, conv *correlator) {
	callsByID := parseToolCallsByID(msgs)
	var rejected []token.ToolCall

	for _, tr := range parseToolResponses(msgs) {
		attrs := []attribute.KeyValue{
			attribute.String("tool.call_id", tr.CallID),
			attribute.String("tool.result", diag.Truncate(tr.Content, 4096)),
		}
		name, ok := conv.toolName(tr.CallID)
		if ok {
			attrs = append(attrs, attribute.String("tool.name", name))
		}

		markers := toolResultMarkers(name, tr.Content)
		attrs = append(attrs, markers...)

		span.AddEvent("llm.tool_result", trace.WithAttributes(attrs...))

		if len(markers) > 0 {
			span.SetAttributes(markers...)
		}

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

// streamResponse отдаёт SSE-поток агенту по мере поступления чанков.
func streamResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc, start time.Time, fixBareGlob bool) {
	span := trace.SpanFromContext(ctx)

	w.Header().Del("Content-Length")
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		log.Printf("streaming not supported by ResponseWriter: flush disabled")
	}

	pr, pw := io.Pipe()
	statsCh := make(chan streamStats, 1)
	go func() {
		collector := token.NewToolCallCollector()
		usage, err := token.CountSSE(pr, collector)
		pr.Close()
		log.Printf("tokens: prompt=%d completion=%d total=%d estimated=%v finish=%s chunks=%d tool_calls=%d err=%v",
			usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
			usage.Estimated, usage.FinishReason, usage.Chunks, len(collector.Calls()), err)
		statsCh <- streamStats{Usage: usage, ToolCalls: collector.Calls()}
	}()

	fixer := newSSEFixer(w, pw, flusher, span, fixBareGlob, start)
	ttft, err := fixer.Run(resp.Body)

	if err != nil {
		if errors.Is(err, errClientWrite) {
			log.Printf("write to client: %v", err)
			cancel()
		} else if errors.Is(err, context.Canceled) {
			log.Printf("client disconnected, stream stopped")
		} else {
			log.Printf("read upstream: %v", err)
		}
		pw.CloseWithError(err)
		applyUsage(span, statsCh, ttft)
		return
	}

	pw.Close()
	applyUsage(span, statsCh, ttft)
}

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
	for _, value := range src.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				dst.Del(name)
			}
		}
	}
}
