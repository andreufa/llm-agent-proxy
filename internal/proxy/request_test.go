package proxy

import (
	"encoding/json"
	"testing"
)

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

func TestEncodeMessagesEmpty(t *testing.T) {
	if got := encodeMessages(nil); got != "[]" {
		t.Fatalf("encodeMessages(nil) = %q, want []", got)
	}
}

func TestEncodeMessagesKeepsOrder(t *testing.T) {
	msgs := []json.RawMessage{
		json.RawMessage(`{"role":"system","content":"a"}`),
		json.RawMessage(`{"role":"user","content":"b"}`),
	}
	got := encodeMessages(msgs)
	want := `[{"role":"system","content":"a"},{"role":"user","content":"b"}]`
	if got != want {
		t.Fatalf("encodeMessages = %q, want %q", got, want)
	}
}
