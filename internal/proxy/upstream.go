package proxy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"

	"llm.agent.proxy/internal/config"
)

// errBuildRequest — не удалось сформировать исходящий запрос (маршрут, метод).
// Хендлер отличает её от сетевых ошибок апстрима: 500 вместо 502.
var errBuildRequest = errors.New("build upstream request")

func newUpstreamClient(cfg *config.Config) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = cfg.ResponseHeaderTimeout
	return &http.Client{Transport: transport}
}

// upstream — транспорт до LLM-провайдера: сборка исходящего запроса,
// заголовков и копирование ответных заголовков обратно клиенту.
type upstream struct {
	cfg    *config.Config
	client *http.Client
}

func newUpstream(cfg *config.Config) *upstream {
	return &upstream{cfg: cfg, client: newUpstreamClient(cfg)}
}

// forward шлёт тело запроса апстриму, сохраняя путь и query исходного запроса.
func (u *upstream) forward(ctx context.Context, r *http.Request, body []byte) (*http.Response, error) {
	upstreamURL := u.cfg.UpstreamURL + r.URL.Path
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}

	reqUp, err := http.NewRequestWithContext(ctx, r.Method, upstreamURL, bytes.NewReader(body))
	if err != nil {
		return nil, errors.Join(errBuildRequest, err)
	}

	reqUp.Header.Set("Content-Type", "application/json")
	reqUp.Header.Set("Authorization", "Bearer "+u.cfg.APIKey)
	reqUp.Header.Set("Accept", r.Header.Get("Accept"))

	return u.client.Do(reqUp)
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
