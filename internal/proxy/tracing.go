package proxy

import (
	"log"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("llm.agent.proxy")

// applyUsage дожидается счётчика токенов (недолго) и вешает атрибуты на спан.
func applyUsage(conv *correlator, span trace.Span, statsCh <-chan streamStats, ttft time.Duration) {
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
		if s.Output != "" {
			span.SetAttributes(
				attribute.String("output.value", truncate(s.Output, 4096)),
				attribute.String("output.mime_type", "text/plain"),
			)
		}
		if s.PromptTokens > 0 {
			span.SetAttributes(attribute.Int("llm.token_count.cache_hit_pct",
				s.PromptCacheHitTokens*100/s.PromptTokens))
		}
	case <-time.After(2 * time.Second):
		log.Printf("applyUsage: timed out waiting for token stats — tool-call annotation skipped")
	}
}
