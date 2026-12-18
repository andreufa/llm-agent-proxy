package server

import (
	"log"
	"net/http"
	"time"

	"llm.agent.proxy/internal/config"
	"llm.agent.proxy/internal/middleware"
	"llm.agent.proxy/internal/proxy"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func NewServer(cfg *config.Config) *http.Server {

	auth := middleware.Auth(cfg.ProxyAPIKey)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("POST /v1/chat/completions", auth(proxy.NewHandler(cfg)))
	mux.Handle("GET /v1/models", auth(proxy.NewPassthroughHandler(cfg)))
	mux.Handle("GET /metrics", promhttp.Handler())

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           middleware.Logging(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("proxy listening on %s -> %s (model: %s)",
		cfg.ListenAddr, cfg.UpstreamURL, cfg.Model)
	return srv
}
