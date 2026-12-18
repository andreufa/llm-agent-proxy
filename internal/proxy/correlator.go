package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/token"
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
	order []string            // порядок вставки ключей — для FIFO-вытеснения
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

// maxChainWindow — сколько сообщений назад ищем родителя. Больше 6, потому
// что клиент переписывает хвост истории (вставляет/убирает пустые контекстные
// сообщения), и предыдущий полный префикс может лежать глубже двух-трёх ходов.
const maxChainWindow = 25

// findParent ищет самый длинный известный префикс истории (не глубже
// maxChainWindow сообщений назад). Возвращает найденную информацию и длину
// префикса, чтобы вызывающий понимал, какие сообщения новые.
func (c *correlator) findParent(msgs []json.RawMessage) (callInfo, int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := len(msgs) - 1; k >= 1 && len(msgs)-k <= maxChainWindow; k-- {
		if info, ok := c.calls[hashMessages(msgs[:k])]; ok {
			return info, k, true
		}
	}
	return callInfo{}, 0, false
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
	if _, exists := c.calls[key]; !exists {
		c.order = append(c.order, key)
	}
	c.calls[key] = callInfo{parent: sc, session: session, step: step}
	// FIFO: вытесняем старейшие разговоры, сохраняя свежие (не сброс целиком).
	for len(c.calls) > c.limit {
		old := c.order[0]
		c.order = c.order[1:]
		delete(c.calls, old)
	}
}

// runtimeMarkerRe — служебные теги Codewhale, вшитые в содержимое сообщений
// (system-reminder, runtime_event, turn_meta, счётчики harness). Они меняются
// между ходами (step/ctx/in/out), из-за чего префикс истории расходится.
// (?s) — чтобы .*? переходил через переносы строк внутри тегов.
var runtimeMarkerRe = regexp.MustCompile(`(?s)<codewhale:runtime_event[^>]*>.*?</codewhale:runtime_event>|<system-reminder>.*?</system-reminder>|<turn_meta>.*?</turn_meta>|<turn_meta_unchanged\s*/>|\[harness\][^\r\n]*`)

// isEmptyJSON — значение, которое не должно отличать сообщение при хешировании:
// null, пустая строка, пустой массив или пустой объект. Клиент шлёт content/
// tool_calls то как null, то как "", то вообще опускает поле.
func isEmptyJSON(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

// canonicalizeValue рекурсивно канонизирует JSON-значение: вычищает служебные
// теги из строк и выкидывает пустые значения (null/""/[]/{}), чтобы хеш не
// зависел от того, как клиент сериализовал пустые поля.
func canonicalizeValue(v any) any {
	switch x := v.(type) {
	case string:
		s := runtimeMarkerRe.ReplaceAllString(x, "")
		// После вычистки тегов остаются только переносы строк между ними,
		// и их количество плавает между ходами — обрезаем краевой пробел.
		return strings.TrimSpace(s)
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			if ce := canonicalizeValue(e); !isEmptyJSON(ce) {
				out = append(out, ce)
			}
		}
		return out
	case map[string]any:
		for k, e := range x {
			ce := canonicalizeValue(e)
			if isEmptyJSON(ce) {
				delete(x, k)
			} else {
				x[k] = ce
			}
		}
		return x
	default:
		return v
	}
}

// canonicalMessage приводит сообщение к канонической форме для хеша:
// убирает reasoning_content (thinking-модель deepseek-v4-pro переписывает
// его между ходами, из-за чего байтовый префикс расходится), вычищает
// служебные теги Codewhale, выкидывает пустые поля и сортирует ключи JSON.
// Не JSON — возвращается как есть.
func canonicalMessage(raw json.RawMessage) []byte {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	delete(obj, "reasoning_content")
	obj = canonicalizeValue(obj).(map[string]any)
	b, err := json.Marshal(obj) // encoding/json сортирует ключи map
	if err != nil {
		return raw
	}
	return b
}

// hashMessages — sha256 канонизированных сообщений. Пустые контекстные
// сообщения (после канонизации остался только role) пропускаются: клиент
// вставляет/убирает их между ходами, из-за чего индексы сдвигаются.
func hashMessages(msgs []json.RawMessage) string {
	h := sha256.New()
	for _, m := range msgs {
		c := canonicalMessage(m)
		if isEmptyMessage(c) {
			continue
		}
		h.Write(c)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// isEmptyMessage — после канонизации от сообщения остался только role
// (пустой контекстный вброс Codewhale: теги вычищены, content пуст,
// tool_calls нет). Такие сообщения не несут смысла и не должны влиять на хеш.
func isEmptyMessage(canon []byte) bool {
	var m map[string]any
	if err := json.Unmarshal(canon, &m); err != nil {
		return false
	}
	if len(m) != 1 {
		return false
	}
	_, ok := m["role"]
	return ok
}

// lastCanonicalMsgs — сырые сообщения предыдущего запроса (для диагностики,
// какое именно сообщение расходится после канонизации).
var (
	lastMsgsMu sync.Mutex
	lastMsgs   []json.RawMessage
)

// diffCanonicalMessages возвращает индекс первого сообщения, чья каноническая
// форма расходится с прошлым запросом, и сырые тела обоих сообщений.
// ok=false — первый запрос процесса или все общие сообщения совпали.
func diffCanonicalMessages(msgs []json.RawMessage) (idx int, prevRaw, curRaw []byte, ok bool) {
	lastMsgsMu.Lock()
	defer lastMsgsMu.Unlock()
	prev := lastMsgs
	lastMsgs = msgs
	if prev == nil {
		return 0, nil, nil, false
	}
	n := len(prev)
	if len(msgs) < n {
		n = len(msgs)
	}
	for i := 0; i < n; i++ {
		if !bytes.Equal(canonicalMessage(prev[i]), canonicalMessage(msgs[i])) {
			return i, prev[i], msgs[i], true
		}
	}
	return n, nil, nil, false
}
