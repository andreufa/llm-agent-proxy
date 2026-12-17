package proxy

import (
	"encoding/json"
	"log"
	"strconv"
	"strings"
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
	suspects := findSuspiciousArgs(calls)
	for _, s := range suspects {
		span.AddEvent("proxy.tool_call.suspect", trace.WithAttributes(
			attribute.String("tool.name", s.ToolName),
			attribute.String("field", s.Field),
			attribute.String("value", s.Value),
			attribute.String("reason", s.Reason),
		))
	}

	// Итоговый счётчик для быстрой фильтрации в Phoenix.
	if len(suspects) > 0 {
		span.SetAttributes(attribute.Int("proxy.suspect_tool_calls", len(suspects)))
	}
}

// annotateRepairedToolCalls помечает на спане починки аргументов инструмента:
// атрибуты agent.tool_call_repaired + note и событие на каждую починку.
func annotateRepairedToolCalls(span trace.Span, toolName string, fixes []fixArg) {
	if len(fixes) == 0 {
		return
	}
	span.SetAttributes(attribute.Bool("agent.tool_call_repaired", true))
	notes := make([]string, 0, len(fixes))
	for _, f := range fixes {
		notes = append(notes, toolName+"."+f.Field+": "+strconv.Quote(f.Original)+" → "+strconv.Quote(f.Fixed))
		span.AddEvent("proxy.tool_call.repaired", trace.WithAttributes(
			attribute.String("tool.name", toolName),
			attribute.String("field", f.Field),
			attribute.String("value", f.Original),
			attribute.String("fixed", f.Fixed),
			attribute.String("reason", f.Reason),
		))
	}
	span.SetAttributes(attribute.String("agent.tool_call_repaired_note", strings.Join(notes, "; ")))
}

// annotateNonStreamToolCalls разбирает не-стримовый ответ апстрима и
// аннотирует его tool_calls так же, как стримовые.
func annotateNonStreamToolCalls(span trace.Span, body []byte) {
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
	if err := json.Unmarshal(body, &resp); err != nil {
		return
	}
	var calls []token.ToolCall
	for _, ch := range resp.Choices {
		for _, tc := range ch.Message.ToolCalls {
			calls = append(calls, token.ToolCall{Name: tc.Function.Name, Arguments: tc.Function.Arguments})
		}
	}
	if len(calls) > 0 {
		annotateSuspiciousToolCalls(span, calls)
	}
}

// fixNonStreamToolCalls разбирает не-стримовый ответ, аннотирует подозрительные
// вызовы и (если enabled) чинит голые glob в аргументах tool_calls. Возвращает
// тело для отдачи: исходное байт в байт, если чинить нечего или флаг выключен.
func fixNonStreamToolCalls(span trace.Span, body []byte, enabled bool) []byte {
	annotateNonStreamToolCalls(span, body)
	if !enabled {
		return body
	}

	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		return body // не JSON — чинить нечего
	}

	changed := false
	choices, _ := resp["choices"].([]any)
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := cm["message"].(map[string]any)
		if !ok {
			continue
		}
		tcs, _ := msg["tool_calls"].([]any)
		for _, t := range tcs {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := tm["function"].(map[string]any)
			if !ok {
				continue
			}
			args, ok := fn["arguments"].(string)
			if !ok {
				continue
			}
			fixed, fixes := fixBareGlobArgs(args)
			if len(fixes) == 0 {
				continue
			}
			name, _ := fn["name"].(string)
			fn["arguments"] = fixed
			changed = true
			annotateRepairedToolCalls(span, name, fixes)
		}
	}

	if !changed {
		return body
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return body
	}
	return out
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
		log.Printf("applyUsage: timed out waiting for token stats — tool-call annotation skipped")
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

// lastRawBody — тело предыдущего запроса (любой сессии). Диагностика:
// показывает, что именно меняется между соседними ходами, когда findParent
// упорно возвращает known=false. Сессия не важна — агент шлёт ходы подряд.
var (
	lastRawMu   sync.Mutex
	lastRawBody []byte
)

// diffLastRequest сравнивает тело с телом предыдущего запроса. ok=false —
// это первый запрос процесса, сравнивать не с чем.
func diffLastRequest(body []byte) (prevLen, divergence int, ok bool) {
	lastRawMu.Lock()
	defer lastRawMu.Unlock()
	prev := lastRawBody
	lastRawBody = body
	if prev == nil {
		return 0, 0, false
	}
	return len(prev), firstDiffByte(prev, body), true
}
