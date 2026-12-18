package proxy

import (
	"bytes"
	"encoding/json"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/diag"
	"llm.agent.proxy/internal/token"
)

// annotateToolResults аннотирует спан событиями llm.tool_result и маркерами
// на основе новых сообщений (после найденного префикса). Рисуем событие на
// текущем спане — оно попадёт в тот же трейс, что и исходный llm.tool_call.
func annotateToolResults(span trace.Span, msgs []json.RawMessage, conv *correlator) {
	callsByID := parseToolCallsByID(msgs)
	var rejected []token.ToolCall

	for _, tr := range parseToolResponses(msgs) {
		attrs := []attribute.KeyValue{
			attribute.String("tool.call_id", tr.CallID),
			attribute.String("tool.result", diag.Truncate(tr.Content, 4096)),
		}
		name, ok := conv.toolName(tr.CallID)
		if ok {
			attrs = append(attrs, attribute.String("tool.name", name))
		}

		// Маркеры считаются по полному содержимому, а не по обрезке.
		markers := toolResultMarkers(name, tr.Content)
		attrs = append(attrs, markers...)

		span.AddEvent("llm.tool_result", trace.WithAttributes(attrs...))

		// Дублируем маркеры на спан: фильтры Phoenix работают
		// по атрибутам спанов, а не событий.
		if len(markers) > 0 {
			span.SetAttributes(markers...)
		}

		// Отвергнутые аргументы: связываем ошибку инструмента
		// с исходным вызовом и помечаем его подозрительным.
		if hasInvalidInput(tr.Content) {
			if tc, ok := callsByID[tr.CallID]; ok {
				rejected = append(rejected, tc)
			}
		}
	}

	if len(rejected) > 0 {
		annotateSuspiciousToolCalls(span, rejected)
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

// parseToolCallsByID строит tool_call_id → ToolCall из assistant-сообщений
// истории: имя и аргументы берём из самого вызова, а не из conv, чтобы
// корреляция работала и для «холодного» запроса, где реестр ещё пуст.
func parseToolCallsByID(msgs []json.RawMessage) map[string]token.ToolCall {
	out := make(map[string]token.ToolCall)
	for _, raw := range msgs {
		var m struct {
			Role      string `json:"role"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(raw, &m); err != nil || m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			out[tc.ID] = token.ToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			}
		}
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

// hasInvalidInput — харнесс отверг аргументы (validation feedback).
func hasInvalidInput(content string) bool {
	return strings.Contains(content, `"category":"invalid_input"`) ||
		strings.Contains(content, `"category": "invalid_input"`)
}

// toolResultMarkers извлекает диагностические флаги из содержимого
// tool-ответа. Проверка идёт по ПОЛНОМУ тексту — до обрезки,
// потому что маркер валидации стоит в начале JSON, а вот schema
// в feedback может вытеснить его за пределы 4 КБ.
func toolResultMarkers(name, content string) []attribute.KeyValue {
	var attrs []attribute.KeyValue

	// Харнесс вернул validation feedback: модель сгенерировала
	// невалидные аргументы, инструмент не исполнялся.
	if hasInvalidInput(content) {
		attrs = append(attrs, attribute.Bool("agent.tool_call_invalid", true))
	}

	// Пустой ответ на поиск инструмента — холостой ход.
	if name == "tool_search" {
		attrs = append(attrs, attribute.Bool("agent.tool_search.found", content != ""))
	}

	return attrs
}
