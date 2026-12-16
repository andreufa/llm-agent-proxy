package proxy

import (
	"bytes"
	"io"
	"log"
	"net/http"

	"llm.agent.proxy/internal/config"
)

// NewPassthroughHandler пробрасывает запрос к апстриму без разбора —
// для эндпоинтов, которые прокси специально не обрабатывает (например
// GET /v1/models, чтобы клиенты могли спросить список моделей).
func NewPassthroughHandler(cfg *config.Config) http.HandlerFunc {
	client := newUpstreamClient(cfg)

	return func(w http.ResponseWriter, r *http.Request) {
		upstream := cfg.UpstreamURL + r.URL.Path
		if r.URL.RawQuery != "" {
			upstream += "?" + r.URL.RawQuery
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, (10<<20)+1))
		if err != nil {
			http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		defer r.Body.Close()

		reqUp, err := http.NewRequestWithContext(r.Context(), r.Method, upstream, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "build request: "+err.Error(), http.StatusInternalServerError)
			return
		}
		reqUp.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		if v := r.Header.Get("Content-Type"); v != "" {
			reqUp.Header.Set("Content-Type", v)
		}
		if v := r.Header.Get("Accept"); v != "" {
			reqUp.Header.Set("Accept", v)
		}

		resp, err := client.Do(reqUp)
		if err != nil {
			if r.Context().Err() != nil {
				log.Printf("client disconnected, upstream request aborted")
				return
			}
			http.Error(w, "upstream unreachable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		if _, err := io.Copy(w, resp.Body); err != nil {
			log.Printf("copy response: %v", err)
		}
	}
}
