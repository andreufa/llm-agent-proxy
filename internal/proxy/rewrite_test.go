package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/token"
)

func noopSpan() trace.Span {
	return trace.SpanFromContext(context.Background())
}

// testFixer прогоняет SSE-поток через фиксер и возвращает оба выхода.
func testFixer(t *testing.T, sse string, enabled bool) (client, stats string) {
	t.Helper()
	var clientBuf, statsBuf bytes.Buffer
	f := newSSEFixer(&clientBuf, &statsBuf, nil, noopSpan(), enabled, time.Now())
	if _, err := f.Run(strings.NewReader(sse)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return clientBuf.String(), statsBuf.String()
}

// toolCallsFromSSE — восстанавливает tool_calls из SSE так же, как это делает
// OpenAI-совместимый клиент (конкатенация дельт).
func toolCallsFromSSE(t *testing.T, sse string) []token.ToolCall {
	t.Helper()
	collector := token.NewToolCallCollector()
	if _, err := token.CountSSE(strings.NewReader(sse), collector); err != nil {
		t.Fatalf("CountSSE: %v", err)
	}
	return collector.Calls()
}

func TestSSEFixerRepairsBareGlob(t *testing.T) {
	sse := `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"grep_files","arguments":"{\"include\":[\"*.js"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"]}"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`

	client, stats := testFixer(t, sse, true)

	calls := toolCallsFromSSE(t, client)
	if len(calls) != 1 {
		t.Fatalf("client tool_calls = %d, want 1", len(calls))
	}
	if calls[0].Name != "grep_files" {
		t.Errorf("client tool name = %q, want grep_files", calls[0].Name)
	}
	if calls[0].ID != "call_1" {
		t.Errorf("client tool id = %q, want call_1", calls[0].ID)
	}
	if calls[0].Arguments != `{"include":["./*.js"]}` {
		t.Errorf("client arguments = %q, want fixed bare glob", calls[0].Arguments)
	}

	// stats получает исходный поток — модель сгенерила голый *.js.
	statCalls := toolCallsFromSSE(t, stats)
	if len(statCalls) != 1 {
		t.Fatalf("stats tool_calls = %d, want 1", len(statCalls))
	}
	if statCalls[0].Arguments != `{"include":["*.js"]}` {
		t.Errorf("stats arguments = %q, want original bare glob", statCalls[0].Arguments)
	}
}

func TestSSEFixerDisabledPassesThrough(t *testing.T) {
	sse := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"grep_files","arguments":"{\"include\":[\"*.js"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"]}"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`

	client, stats := testFixer(t, sse, false)

	calls := toolCallsFromSSE(t, client)
	if len(calls) != 1 {
		t.Fatalf("client tool_calls = %d, want 1", len(calls))
	}
	if calls[0].Arguments != `{"include":["*.js"]}` {
		t.Errorf("client arguments = %q, want unchanged when disabled", calls[0].Arguments)
	}
	// Выключено = полный passthrough: байты клиенту уходят без изменений.
	if client != stats {
		t.Errorf("disabled stream: client != stats\nclient=%q\nstats =%q", client, stats)
	}
}

func TestSSEFixerNoBareGlobReplaysVerbatim(t *testing.T) {
	sse := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_2","type":"function","function":{"name":"grep_files","arguments":"{\"path\":\"plain.go\"}"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`

	client, stats := testFixer(t, sse, true)

	calls := toolCallsFromSSE(t, client)
	if len(calls) != 1 {
		t.Fatalf("client tool_calls = %d, want 1", len(calls))
	}
	if calls[0].Arguments != `{"path":"plain.go"}` {
		t.Errorf("client arguments = %q, want unchanged", calls[0].Arguments)
	}

	// Без починки клиенту уходят исходные события байт в байт.
	if client != stats {
		t.Errorf("no-fix stream: client != stats\nclient=%q\nstats =%q", client, stats)
	}
}

func TestSSEFixerContentStreamsImmediately(t *testing.T) {
	// Контент-дельта не буферизуется: идёт в client до tool_calls/финиша.
	sse := `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`

	client, stats := testFixer(t, sse, true)
	if !strings.Contains(client, `"content":"hello"`) || !strings.Contains(client, `"content":" world"`) {
		t.Errorf("content deltas missing from client stream: %q", client)
	}
	if client != stats {
		t.Errorf("content-only stream: client != stats\nclient=%q\nstats =%q", client, stats)
	}
}

func TestFixNonStreamToolCalls(t *testing.T) {
	body := []byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"grep_files","arguments":"{\"include\":[\"*.js\"]}"}}]}}]}`)
	fixed := fixNonStreamToolCalls(noopSpan(), body, true)

	var resp struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(fixed, &resp); err != nil {
		t.Fatalf("unmarshal fixed: %v", err)
	}
	if got := resp.Choices[0].Message.ToolCalls[0].Function.Arguments; got != `{"include":["./*.js"]}` {
		t.Errorf("arguments = %q, want fixed bare glob", got)
	}
}

func TestFixNonStreamToolCallsNoChange(t *testing.T) {
	body := []byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"grep_files","arguments":"{\"path\":\"main.go\"}"}}]}}]}`)
	fixed := fixNonStreamToolCalls(noopSpan(), body, true)
	if !bytes.Equal(fixed, body) {
		t.Errorf("no-fix body changed:\ngot  %s\nwant %s", fixed, body)
	}
}

func TestFixNonStreamToolCallsDisabled(t *testing.T) {
	body := []byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"grep_files","arguments":"{\"include\":[\"*.js\"]}"}}]}}]}`)
	fixed := fixNonStreamToolCalls(noopSpan(), body, false)
	if !bytes.Equal(fixed, body) {
		t.Errorf("disabled body changed: got %s", fixed)
	}
}
