package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"

	"strings"

	"go.opentelemetry.io/otel/trace"
	"llm.agent.proxy/internal/token"

	"go.opentelemetry.io/otel/attribute"
)

// callInfo — что известно о прошлом вызове разговора: его SpanContext
// (родитель для следующего) и session.id для Phoenix.
type callInfo struct {
	parent  trace.SpanContext
	session string
	step    int
}

// correlator склеивает последовательные LLM-вызовы одного разговора
// в один трейс: история следующего запроса содержит историю предыдущего.
type correlator struct {
	mu    sync.Mutex
	calls map[string]callInfo // hash(messages) → информация о вызове
	names map[string]string   // tool_call_id → tool.name (для связки с ответами)
	limit int
}

func newCorrelator() *correlator {
	return &correlator{
		calls: make(map[string]callInfo),
		names: make(map[string]string),
		limit: 1024,
	}
}

// recordToolCalls запоминает имена вызванных инструментов по их call_id.
// Вызывается из applyUsage, когда коллектор собрал tool_calls.
func (c *correlator) recordToolCalls(tcs []token.ToolCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tc := range tcs {
		c.names[tc.ID] = tc.Name
	}
	// защита от роста: реестр — не история, а рабочий индекс
	if len(c.names) > c.limit*4 {
		c.names = make(map[string]string)
	}
}

// toolName возвращает имя инструмента по его call_id.
func (c *correlator) toolName(callID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	name, ok := c.names[callID]
	return name, ok
}

// findParent ищет самый длинный известный префикс истории (не глубже 6
// сообщений назад — за один шаг агент добавляет пару сообщений).
func (c *correlator) findParent(msgs []json.RawMessage) (callInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := len(msgs) - 1; k >= 1 && len(msgs)-k <= 6; k-- {
		if info, ok := c.calls[hashMessages(msgs[:k])]; ok {
			return info, true
		}
	}
	return callInfo{}, false
}

// store запоминает вызов: полный хеш истории → SpanContext и session.
func (c *correlator) store(msgs []json.RawMessage, sc trace.SpanContext, session string, step int) {
	if len(msgs) == 0 {
		return
	}
	key := hashMessages(msgs)
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[key] = callInfo{parent: sc, session: session, step: step}
}

// hashMessages — sha256 канонизированных сообщений. json.Compact убирает
// разницу в форматировании; порядок ключей внутри сообщения агент шлёт
// стабильный. Если хешировать не удалось — вызов просто станет новым корнем.
func hashMessages(msgs []json.RawMessage) string {
	h := sha256.New()
	for _, m := range msgs {
		var buf bytes.Buffer
		if err := json.Compact(&buf, m); err != nil {
			return ""
		}
		h.Write(buf.Bytes())
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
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

// truncate обрезает длинный результат, чтобы не раздувать спан.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// toolResultMarkers извлекает диагностические флаги из содержимого
// tool-ответа. Проверка идёт по ПОЛНОМУ тексту — до обрезки,
// потому что маркер валидации стоит в начале JSON, а вот schema
// в feedback может вытеснить его за пределы 4 КБ.

func toolResultMarkers(name, content string) []attribute.KeyValue {
	var attrs []attribute.KeyValue

	// Харнесс вернул validation feedback: модель сгенерировала
	// невалидные аргументы, инструмент не исполнялся.
	if strings.Contains(content, `"category":"invalid_input"`) ||
		strings.Contains(content, `"category": "invalid_input"`) {
		attrs = append(attrs, attribute.Bool("agent.tool_call_invalid", true))
	}

	// Пустой ответ на поиск инструмента — холостой ход.
	if name == "tool_search" {
		attrs = append(attrs, attribute.Bool("agent.tool_search.found", content != ""))
	}

	return attrs
}
