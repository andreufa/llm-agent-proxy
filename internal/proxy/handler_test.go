package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestStreamResponseDropsContentLength — регрессия: стрим меняет длину тела
// (починка tool_calls), поэтому нельзя пробрасывать Content-Length апстрима.
// Иначе клиент видит Content-Length, не совпадающий с фактическим телом.
func TestStreamResponseDropsContentLength(t *testing.T) {
	sse := `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"grep_files","arguments":"{\"include\":[\"*.js"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"]}"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": {"text/event-stream"},
		},
		Body: io.NopCloser(strings.NewReader(sse)),
	}

	w := httptest.NewRecorder()
	// Эмулируем copyHeaders: апстрим прислал Content-Length.
	w.Header().Set("Content-Length", "999999")

	streamResponse(context.Background(), w, resp, func() {}, time.Now(), newCorrelator(), true)

	if got := w.Header().Get("Content-Length"); got != "" {
		t.Errorf("Content-Length = %q, want removed (chunked SSE)", got)
	}
	if !strings.Contains(w.Body.String(), "./*.js") {
		t.Errorf("fixed bare glob missing from client stream: %q", w.Body.String())
	}
}
