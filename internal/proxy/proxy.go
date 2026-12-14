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

	"llm.agent.proxy/internal/config"
	"llm.agent.proxy/internal/token"
)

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

		upstreamURL := cfg.UpstreamURL + r.URL.Path
		req, err := http.NewRequestWithContext(reqCtx, r.Method, upstreamURL, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "build request: "+err.Error(), http.StatusInternalServerError)
			return
		}

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		req.Header.Set("Accept", r.Header.Get("Accept"))

		resp, err := client.Do(req)
		if err != nil {
			// context.Canceled — мы сами оборвали запрос, это не ошибка апстрима.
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
			streamResponse(w, resp, cancel)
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
func streamResponse(w http.ResponseWriter, resp *http.Response, cancel context.CancelFunc) {
	w.WriteHeader(resp.StatusCode)

	flusher, ok := w.(http.Flusher)
	if !ok {
		log.Printf("streaming not supported by ResponseWriter")
		return
	}

	pr, pw := io.Pipe()
	go func() {
		usage, err := token.CountSSE(pr)
		log.Printf("tokens: prompt=%d completion=%d total=%d estimated=%v finish=%s chunks=%d err=%v",
			usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
			usage.Estimated, usage.FinishReason, usage.Chunks, err)
	}()

	mw := io.MultiWriter(w, pw)
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := mw.Write(buf[:n]); werr != nil {
				log.Printf("write to client: %v", werr)
				cancel() // рвём апстрим — токены больше не сжигаем
				pw.CloseWithError(werr)
				return
			}
			flusher.Flush()
		}
		if err == io.EOF {
			pw.Close() // корректное завершение
			return
		}
		if err != nil {
			// context.Canceled — это наш cancel() после отвала клиента,
			// отдельного крика не заслуживает.
			if errors.Is(err, context.Canceled) {
				log.Printf("upstream stream aborted (client gone)")
			} else {
				log.Printf("read upstream: %v", err)
			}
			pw.CloseWithError(err)
			return
		}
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
