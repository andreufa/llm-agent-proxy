package server

import (
	"log"
	"net/http"
	"time"

	"llm.agent.proxy/internal/config"
	"llm.agent.proxy/internal/middleware"
	"llm.agent.proxy/internal/proxy"
)

func NewServer(cfg *config.Config) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("POST /v1/chat/completions", proxy.NewHandler(cfg))
	mux.Handle("GET /v1/models", proxy.NewPassthroughHandler(cfg))

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           middleware.Logging(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("proxy listening on %s -> %s (model: %s)",
		cfg.ListenAddr, cfg.UpstreamURL, cfg.Model)
	return srv
}
