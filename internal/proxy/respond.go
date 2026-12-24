package proxy

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/diag"
	"llm.agent.proxy/internal/metrics"
	"llm.agent.proxy/internal/token"
)

// streamResponse отдаёт SSE-поток агенту по мере поступления чанков.
// cancel вызывается, если клиент ушёл — апстрим перестаёт генерировать.
func streamResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc, start time.Time, conv *correlator, fixBareGlob bool) {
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
		content := token.NewContentCollector()
		usage, err := token.CountSSE(pr, collector, content)
		// Читатель больше не нужен: закрываем, чтобы незакрытый писатель
		// не заблокировал цикл, если апстрим шлёт байты после [DONE].
		pr.Close()
		log.Printf("tokens: prompt=%d completion=%d total=%d estimated=%v finish=%s chunks=%d tool_calls=%d err=%v",
			usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
			usage.Estimated, usage.FinishReason, usage.Chunks, len(collector.Calls()), err)
		statsCh <- streamStats{Usage: usage, ToolCalls: collector.Calls(), Output: content.String()}
	}()

	// stats (pw) получает исходный поток — токены и событие llm.tool_call
	// отражают то, что реально сгенерила модель. client (w) получает поток
	// с починенными голыми glob в tool_calls.
	fixer := newSSEFixer(w, pw, flusher, span, fixBareGlob, start)
	ttft, err := fixer.Run(resp.Body)

	// TTFB стрима: время до первого байта, посчитанное в фиксере.
	if ttft > 0 {
		metrics.UpstreamLatency.Observe(ttft.Seconds())
	}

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
		applyUsage(conv, span, statsCh, ttft)
		return
	}

	pw.Close() // корректное завершение
	applyUsage(conv, span, statsCh, ttft)
}

// handleNonStream отдаёт не-стримовый ответ целиком. Читаем до отдачи
// заголовков, чтобы починка не разошлась с Content-Length. Возвращает
// ошибку чтения тела — вызывающий выставит статус upstream_error.
func (h *Handler) handleNonStream(w http.ResponseWriter, resp *http.Response, span trace.Span, start time.Time) error {
	// Не-стрим: TTFB — время до заголовков апстрима.
	metrics.UpstreamLatency.Observe(time.Since(start).Seconds())

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.String("output.value", diag.Truncate(string(respBody), 4096)),
		attribute.String("output.mime_type", "application/json"),
	)
	respBody = fixNonStreamToolCalls(span, respBody, h.cfg.FixBareGlob)
	w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(respBody); err != nil {
		log.Printf("write non-stream response: %v", err)
	}
	return nil
}
