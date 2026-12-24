package proxy

import (
	"bytes"
	"encoding/json"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// annotateToolResults аннотирует спан событиями llm.tool_result для новых
// сообщений (после найденного префикса): результат попадает в тот же трейс,
// что и исходный llm.tool_call.
func annotateToolResults(span trace.Span, msgs []json.RawMessage, conv *correlator) {
	for _, tr := range parseToolResponses(msgs) {
		attrs := []attribute.KeyValue{
			attribute.String("tool.call_id", tr.CallID),
			attribute.String("tool.result", truncate(tr.Content, 4096)),
		}
		if name, ok := conv.toolName(tr.CallID); ok {
			attrs = append(attrs, attribute.String("tool.name", name))
		}
		span.AddEvent("llm.tool_result", trace.WithAttributes(attrs...))
	}
}

// toolResponse — результат вызова инструмента из истории запроса.
type toolResponse struct {
	CallID  string
	Content string
}

// parseToolResponses вынимает из истории сообщения роли "tool" —
// это результаты вызовов инструментов с прошлого хода.
func parseToolResponses(msgs []json.RawMessage) []toolResponse {
	var out []toolResponse
	for _, raw := range msgs {
		var m struct {
			Role       string          `json:"role"`
			ToolCallID string          `json:"tool_call_id"`
			Content    json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &m); err != nil || m.Role != "tool" || m.ToolCallID == "" {
			continue // свежая переменная на каждой итерации — поля не протекают
		}
		out = append(out, toolResponse{
			CallID:  m.ToolCallID,
			Content: contentToString(m.Content),
		})
	}
	return out
}

// contentToString приводит content к строке: чаще это строка,
// но некоторые клиенты шлют массив частей.
func contentToString(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}

// truncate — обрезка строки до n байт (для атрибутов спанов).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
