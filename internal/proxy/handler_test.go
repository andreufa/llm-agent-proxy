package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStreamResponseDropsContentLength — стрим отдаётся chunked, поэтому
// Content-Length апстрима нельзя пробрасывать клиенту.
func TestStreamResponseDropsContentLength(t *testing.T) {
	sse := `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}]}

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

	streamResponse(context.Background(), w, resp, func() {}, newCorrelator())

	if got := w.Header().Get("Content-Length"); got != "" {
		t.Errorf("Content-Length = %q, want removed (chunked SSE)", got)
	}
	if !strings.Contains(w.Body.String(), "data: [DONE]") {
		t.Errorf("client stream should pass through [DONE], got %q", w.Body.String())
	}
}
