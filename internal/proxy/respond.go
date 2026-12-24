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

	"llm.agent.proxy/internal/token"
)

// streamResponse отдаёт SSE-поток агенту по мере поступления чанков,
// параллельно считая токены и tool_calls для аннотации спана.
// cancel вызывается, если клиент ушёл — апстрим перестаёт генерировать.
func streamResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc, conv *correlator) {
	span := trace.SpanFromContext(ctx)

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

	buf := make([]byte, 32*1024)
	start := time.Now()
	var ttft time.Duration

	// Пишем каждый чанк клиенту и счётчику токенов; на первой записи
	// фиксируем TTFT. Ошибка записи клиенту рвёт апстрим.
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if ttft == 0 {
				ttft = time.Since(start)
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				pw.CloseWithError(werr)
				cancel()
				applyUsage(conv, span, statsCh, ttft)
				return
			}
			if canFlush {
				flusher.Flush()
			}
			if _, werr := pw.Write(buf[:n]); werr != nil && !errors.Is(werr, io.ErrClosedPipe) {
				pw.CloseWithError(werr)
				cancel()
				applyUsage(conv, span, statsCh, ttft)
				return
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				log.Printf("client disconnected, stream stopped")
			} else {
				log.Printf("read upstream: %v", err)
			}
			pw.CloseWithError(err)
			applyUsage(conv, span, statsCh, ttft)
			return
		}
	}

	pw.Close() // корректное завершение
	applyUsage(conv, span, statsCh, ttft)
}

// handleNonStream отдаёт не-стримовый ответ целиком. Читаем до отдачи
// заголовков, чтобы Content-Length совпал с телом, и параллельно кладём
// тело ответа в output.value спана.
func (h *Handler) handleNonStream(w http.ResponseWriter, resp *http.Response, span trace.Span) error {
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	span.SetAttributes(
		attribute.String("output.value", truncate(string(respBody), 4096)),
		attribute.String("output.mime_type", "application/json"),
	)
	w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(respBody); err != nil {
		log.Printf("write non-stream response: %v", err)
	}
	return nil
}
