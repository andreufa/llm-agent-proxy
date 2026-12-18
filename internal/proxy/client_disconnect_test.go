package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm.agent.proxy/internal/config"
)

// TestStreamClientDisconnectCancelsUpstream проверяет, что при уходе клиента
// посреди стрима запрос к апстриму отменяется (токены не сгорают), а прокси
// не падает и продолжает обслуживать запросы.
func TestStreamClientDisconnectCancelsUpstream(t *testing.T) {
	ctxSeen := make(chan struct{}, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream writer is not a Flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		ctx := r.Context()
		for i := 0; i < 20; i++ { // 20 чанков по 100 мс = ~2 с стрима
			select {
			case <-ctx.Done():
				ctxSeen <- struct{}{} // апстрим увидел отмену — то, что проверяем
				return
			case <-time.After(100 * time.Millisecond):
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chunk %d\"}}]}\n\n", i)
			flusher.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	cfg := &config.Config{
		UpstreamURL:           upstream.URL,
		APIKey:                "test-key",
		Model:                 "test-model",
		FixBareGlob:           false,
		ResponseHeaderTimeout: 2 * time.Second,
		TraceIDFile:           filepath.Join(t.TempDir(), "traceid"),
	}

	proxy := httptest.NewServer(NewHandler(cfg))
	defer proxy.Close()

	// Клиент, который рвёт соединение через 300 мс после начала запроса.
	clientCtx, clientCancel := context.WithCancel(context.Background())
	defer clientCancel()
	go func() {
		time.Sleep(300 * time.Millisecond)
		clientCancel()
	}()

	req, err := http.NewRequestWithContext(clientCtx, http.MethodPost,
		proxy.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	// Do вернётся сразу после заголовков; после отмены клиентского контекста
	// соединение закроется — нас интересует только эффект на апстриме.
	_, _ = http.DefaultClient.Do(req)

	select {
	case <-ctxSeen:
		// апстрим отменился вовремя — цель достигнута
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not observe cancellation within 2s: proxy did not propagate client disconnect")
	}

	// Прокси должен остаться жив: здоровый запрос после обрыва.
	healthy, err := http.Post(proxy.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"test-model","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("proxy not serving after disconnect: %v", err)
	}
	defer healthy.Body.Close()
	if healthy.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after disconnect, got %d", healthy.StatusCode)
	}
}
