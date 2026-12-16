package proxy

import (
	"encoding/json"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/token"
)

var tracer = otel.Tracer("llm.agent.proxy")

// annotateSuspiciousToolCalls помечает на спане вызовы инструментов,
// аргументы которых похожи на потенциально проблемные пути (голый glob
// или null-байт). Событие — на каждый подозрительный вызов, счётчик — на спан.
func annotateSuspiciousToolCalls(span trace.Span, calls []token.ToolCall) {
	suspectCount := 0
	for _, tc := range calls {
		var args map[string]any
		if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
			continue // аргументы не JSON-объект — проверять нечего
		}

		// Пробуем найти типичные имена полей для путей.
		for _, key := range []string{"path", "pattern", "glob", "file"} {
			val, ok := args[key].(string)
			if !ok || val == "" {
				continue
			}

			isBare := IsBareGlob(val)
			hasNull := HasNullByte(val)

			if isBare || hasNull {
				suspectCount++
				reason := "bare_glob"
				if !isBare {
					reason = "null_byte"
				}

				span.AddEvent("proxy.tool_call.suspect", trace.WithAttributes(
					attribute.String("tool.name", tc.Name),
					attribute.String("field", key),
					attribute.String("value", val),
					attribute.String("reason", reason),
				))
			}
		}
	}

	// Итоговый счётчик для быстрой фильтрации в Phoenix.
	if suspectCount > 0 {
		span.SetAttributes(attribute.Int("proxy.suspect_tool_calls", suspectCount))
	}
}

// applyUsage дожидается счётчика токенов (недолго) и вешает атрибуты на спан.
func applyUsage(span trace.Span, statsCh <-chan streamStats, ttft time.Duration) {
	if ttft > 0 {
		span.SetAttributes(attribute.Int("llm.ttft_ms", int(ttft.Milliseconds())))
	}
	select {
	case s := <-statsCh:
		conv.recordToolCalls(s.ToolCalls)
		for _, tc := range s.ToolCalls {
			span.AddEvent("llm.tool_call", trace.WithAttributes(
				attribute.String("tool.name", tc.Name),
				attribute.String("tool.arguments", tc.Arguments),
				attribute.String("tool.call_id", tc.ID),
			))

			if tc.Name == "tool_search" {
				span.SetAttributes(attribute.Bool("agent.tool_search", true),
					attribute.String("agent.tool_search.query", tc.Arguments),
				)
			}
		}
		if len(s.ToolCalls) > 0 {
			annotateSuspiciousToolCalls(span, s.ToolCalls)
			names := make([]string, len(s.ToolCalls))
			for i, tc := range s.ToolCalls {
				names[i] = tc.Name
			}
			span.SetAttributes(attribute.StringSlice("llm.tools.invoked", names))
		}
		span.SetAttributes(
			attribute.Int("llm.token_count.prompt", s.PromptTokens),
			attribute.Int("llm.token_count.completion", s.CompletionTokens),
			attribute.Int("llm.token_count.total", s.TotalTokens),
			attribute.Int("llm.token_count.cache_hit", s.PromptCacheHitTokens),
			attribute.Int("llm.token_count.cache_miss", s.PromptCacheMissTokens),
			attribute.Bool("llm.token_count.estimated", s.Estimated),
			attribute.String("llm.finish_reason", s.FinishReason),
			attribute.Int("llm.chunks", s.Chunks),
		)
		if s.PromptTokens > 0 {
			span.SetAttributes(attribute.Int("llm.token_count.cache_hit_pct",
				s.PromptCacheHitTokens*100/s.PromptTokens))
		}
	case <-time.After(2 * time.Second):
	}
}

// firstDiffByte возвращает индекс первого различающегося байта.
// Если тела совпали по всей длине короткого — возвращает длину короткого.
func firstDiffByte(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// lastBodies — тело последнего запроса каждой сессии, чтобы следующий
// ход можно было сравнить побайтово. Капа по размеру, чтобы карта не текла.
var (
	lastBodyMu sync.Mutex
	lastBodies = map[string][]byte{}
)

// prefixDiff — результат побайтового сравнения с прошлым телом сессии.
type prefixDiff struct {
	First    bool   // это первый запрос сессии — сравнивать не с чем
	Diverged int    // смещение первого различия
	PrevLen  int    // длина прошлого тела
	Context  string // кусок вокруг расхождения
}

func diffBodies(session string, body []byte) prefixDiff {
	lastBodyMu.Lock()
	prev, ok := lastBodies[session]
	lastBodies[session] = body
	if len(lastBodies) > 64 {
		lastBodies = make(map[string][]byte)
	}
	lastBodyMu.Unlock()

	if !ok {
		return prefixDiff{First: true}
	}

	off := firstDiffByte(prev, body)
	lo := off - 80
	if lo < 0 {
		lo = 0
	}
	hi := off + 120
	if hi > len(body) {
		hi = len(body)
	}
	return prefixDiff{
		Diverged: off,
		PrevLen:  len(prev),
		Context:  string(body[lo:hi]),
	}
}
