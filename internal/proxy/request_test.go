package proxy

import "testing"

func TestParseChatRequest(t *testing.T) {
	req, err := parseChatRequest([]byte(`{"model":"m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("parseChatRequest: %v", err)
	}
	if req.Model != "m1" || !req.Stream || len(req.Messages) != 1 {
		t.Fatalf("parsed req = %+v, want model=m1 stream=true 1 message", req)
	}
}

func TestParseChatRequestInvalidJSON(t *testing.T) {
	if _, err := parseChatRequest([]byte(`{"model":`)); err == nil {
		t.Fatal("expected error for invalid JSON, got nil")
	}
}
