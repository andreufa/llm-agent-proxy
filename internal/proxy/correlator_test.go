package proxy

import (
	"encoding/json"
	"testing"

	"go.opentelemetry.io/otel/trace"
)

func rawMsgs(raw ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(raw))
	for i, r := range raw {
		out[i] = json.RawMessage(r)
	}
	return out
}

func TestFindParentPrefixChain(t *testing.T) {
	c := newCorrelator()

	turn1 := rawMsgs(`{"role":"system","content":"sys"}`,
		`{"role":"user","content":"hello"}`)

	// первый вызов: известного префикса нет — новый корень.
	if _, _, ok := c.findParent(turn1); ok {
		t.Fatal("ожидался новый корень (known=false)")
	}

	sc1 := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}})
	c.store(turn1, sc1, "sess-1", 1)

	// второй вызов: история содержит историю первого — ищем префикс.
	turn2 := append(append([]json.RawMessage{}, turn1...),
		json.RawMessage(`{"role":"assistant","content":"x"}`),
		json.RawMessage(`{"role":"tool","tool_call_id":"1","content":"res"}`))
	info, prefixLen, ok := c.findParent(turn2)
	if !ok {
		t.Fatal("ожидался найденный родитель")
	}
	if prefixLen != len(turn1) {
		t.Fatalf("prefixLen = %d, want %d", prefixLen, len(turn1))
	}
	if info.session != "sess-1" || info.step != 1 {
		t.Fatalf("info = session=%q step=%d, want sess-1/1", info.session, info.step)
	}
	if info.parent.SpanID() != sc1.SpanID() {
		t.Errorf("родительский span id не совпадает")
	}

	// третий ход цепляется к предыдущему (самый длинный префикс).
	sc2 := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}})
	c.store(turn2, sc2, "sess-1", 2)
	turn3 := append(append([]json.RawMessage{}, turn2...),
		json.RawMessage(`{"role":"assistant","content":"y"}`))
	info3, prefixLen3, ok3 := c.findParent(turn3)
	if !ok3 {
		t.Fatal("ожидался найденный родитель на третьем ходе")
	}
	if prefixLen3 != len(turn2) {
		t.Fatalf("prefixLen = %d, want %d (самый длинный префикс)", prefixLen3, len(turn2))
	}
	if info3.parent.SpanID() != sc2.SpanID() {
		t.Errorf("третий ход должен цепляться к предыдущему спану")
	}
}

func TestFindParentIgnoresFormatting(t *testing.T) {
	c := newCorrelator()
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}})
	msgs := rawMsgs(`{"role":"system","content":"sys"}`, `{"role":"user","content":"hello"}`)
	c.store(msgs, sc, "sess-1", 1)

	// та же история, но user-сообщение с пробелами: json.Compact должен их убрать.
	pretty := rawMsgs(`{"role":"system","content":"sys"}`,
		"{\n  \"role\": \"user\",\n  \"content\": \"hello\"\n}",
		`{"role":"assistant","content":"x"}`)
	_, prefixLen, ok := c.findParent(pretty)
	if !ok {
		t.Fatal("форматирование не должно ломать совпадение префикса")
	}
	if prefixLen != 2 {
		t.Fatalf("prefixLen = %d, want 2", prefixLen)
	}
}

func TestFindParentIgnoresReasoningContent(t *testing.T) {
	c := newCorrelator()
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}})

	// первый ход: assistant содержит reasoning_content (thinking-модель).
	turn1 := rawMsgs(
		`{"role":"user","content":"hello"}`,
		`{"role":"assistant","content":"answer","reasoning_content":"думаю..."}`,
	)
	c.store(turn1, sc, "sess-1", 1)

	// второй ход: клиент переписал reasoning_content у прошлого assistant.
	turn2 := rawMsgs(
		`{"role":"user","content":"hello"}`,
		`{"role":"assistant","content":"answer","reasoning_content":"совсем другое"}`,
		`{"role":"tool","tool_call_id":"1","content":"res"}`,
	)
	info, prefixLen, ok := c.findParent(turn2)
	if !ok {
		t.Fatal("reasoning_content не должен ломать совпадение префикса")
	}
	if prefixLen != len(turn1) {
		t.Fatalf("prefixLen = %d, want %d", prefixLen, len(turn1))
	}
	if info.session != "sess-1" {
		t.Fatalf("session = %q, want sess-1", info.session)
	}
}

func TestFindParentIgnoresRuntimeMarkers(t *testing.T) {
	c := newCorrelator()
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}})

	// system-сообщение с служебными тегами Codewhale; счётчики меняются между ходами.
	sys1 := `{"role":"system","content":"ты агент\n[harness] step 1 | ctx 1k/1M\n<turn_meta>v1</turn_meta>"}`
	turn1 := rawMsgs(sys1, `{"role":"user","content":"hello"}`)
	c.store(turn1, sc, "sess-1", 1)

	sys2 := `{"role":"system","content":"ты агент\n[harness] step 2 | ctx 2k/1M\n<turn_meta>v2</turn_meta>"}`
	turn2 := rawMsgs(sys2, `{"role":"user","content":"hello"}`,
		`{"role":"assistant","content":"x"}`)

	info, prefixLen, ok := c.findParent(turn2)
	if !ok {
		t.Fatal("служебные теги Codewhale не должны ломать совпадение префикса")
	}
	if prefixLen != len(turn1) {
		t.Fatalf("prefixLen = %d, want %d", prefixLen, len(turn1))
	}
	if info.session != "sess-1" {
		t.Fatalf("session = %q, want sess-1", info.session)
	}
}

func TestFindParentIgnoresEmptyContentVariants(t *testing.T) {
	c := newCorrelator()
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}})

	// assistant с пустым content и reasoning_content (thinking-модель).
	turn1 := rawMsgs(`{"role":"user","content":"hello"}`,
		`{"role":"assistant","content":"","reasoning_content":"x"}`)
	c.store(turn1, sc, "sess-1", 1)

	// тот же assistant, но content опущен и reasoning_content другой.
	turn2 := rawMsgs(`{"role":"user","content":"hello"}`,
		`{"role":"assistant","reasoning_content":"y"}`,
		`{"role":"tool","tool_call_id":"1","content":"res"}`)

	info, prefixLen, ok := c.findParent(turn2)
	if !ok {
		t.Fatal("content:\"\" vs отсутствующий content не должны различаться в хеше")
	}
	if prefixLen != len(turn1) {
		t.Fatalf("prefixLen = %d, want %d", prefixLen, len(turn1))
	}
	if info.session != "sess-1" {
		t.Fatalf("session = %q, want sess-1", info.session)
	}
}

func TestFindParentIgnoresWhitespaceVariants(t *testing.T) {
	c := newCorrelator()
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}})

	// content из тегов + разные пробельные хвосты между ними.
	turn1 := rawMsgs(`{"role":"user","content":"\n<turn_meta>x</turn_meta>\n\n\n"}`)
	c.store(turn1, sc, "sess-1", 1)

	turn2 := rawMsgs(`{"role":"user","content":"\n<turn_meta>y</turn_meta>\n"}`,
		`{"role":"assistant","content":"x"}`)

	info, prefixLen, ok := c.findParent(turn2)
	if !ok {
		t.Fatal("пробельные хвосты после вычистки тегов не должны ломать префикс")
	}
	if prefixLen != len(turn1) {
		t.Fatalf("prefixLen = %d, want %d", prefixLen, len(turn1))
	}
	if info.session != "sess-1" {
		t.Fatalf("session = %q, want sess-1", info.session)
	}
}

func TestFindParentIgnoresEmptyContextMessages(t *testing.T) {
	c := newCorrelator()
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{1}})

	turn1 := rawMsgs(`{"role":"user","content":"hello"}`,
		`{"role":"assistant","content":"x"}`)
	c.store(turn1, sc, "sess-1", 1)

	// пустое user-сообщение (контекстный вброс Codewhale) вставлено между ходами.
	turn2 := rawMsgs(`{"role":"user","content":"hello"}`,
		`{"role":"assistant","content":"x"}`,
		`{"role":"user"}`,
		`{"role":"tool","tool_call_id":"1","content":"res"}`)

	info, prefixLen, ok := c.findParent(turn2)
	if !ok {
		t.Fatal("пустые контекстные сообщения не должны ломать префикс")
	}
	// Пустое user-сообщение пропущено в хеше, поэтому совпадение на k=3
	// (raw index), а не на len(turn1)=2: turn2[:3] после фильтра пустых
	// даёт те же два непустых сообщения, что и turn1.
	if prefixLen != 3 {
		t.Fatalf("prefixLen = %d, want 3", prefixLen)
	}
	if info.session != "sess-1" {
		t.Fatalf("session = %q, want sess-1", info.session)
	}
}
