package proxy

import (
	"context"
	"log"
	"os"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/diag"
)

// openSpan открывает спан "chat.completions", продолжая родительский трейс,
// если он уже есть в startCtx. Возвращает ctx со спаном и сам спан.
// Имена атрибутов — OpenInference, их Phoenix показывает в панели LLM-спанов.
func openSpan(startCtx context.Context, model string, stream bool) (context.Context, trace.Span) {
	return tracer.Start(startCtx, "chat.completions",
		trace.WithAttributes(
			attribute.String("openinference.span.kind", "LLM"),
			attribute.String("llm.model_name", model),
			attribute.Bool("llm.is_stream", stream),
		),
	)
}

// writeTraceID пишет trace_id текущего спана в file — для скриптов
// валидации (check_trace.ps1), которые читают id последнего хода.
func writeTraceID(span trace.Span, file string) {
	if sc := span.SpanContext(); sc.HasTraceID() {
		traceID := sc.TraceID().String()
		if err := os.WriteFile(file, []byte(traceID), 0644); err != nil {
			log.Printf("failed to write trace_id to %s: %v", file, err)
		}
	}
}

// applySessionAttrs вешает на спан session.id и agent.step.
// session.id: у корня — свой trace id, у детей — унаследованный;
// Phoenix сгруппирует все трейсы разговора на вкладке Sessions.
// Возвращает sessionID — он нужен хендлеру для store и диффа.
func applySessionAttrs(span trace.Span, info callInfo) string {
	sessionID := info.session
	if sessionID == "" {
		sessionID = span.SpanContext().TraceID().String()
	}
	span.SetAttributes(
		attribute.String("session.id", sessionID),
		attribute.Int("agent.step", info.step+1),
	)
	return sessionID
}

// recordPrefixDivergence — побайтовый дифф с телом прошлого запроса этой
// сессии: показывает, ГДЕ именно история перестала совпадать байт в байт.
func recordPrefixDivergence(span trace.Span, sessionID string, body []byte) {
	d := diag.DiffBodies(sessionID, body)
	diag.LogByteDiff(sessionID, d.First, d.Diverged, d.PrevLen, d.Context)
	if d.First {
		return
	}
	span.SetAttributes(
		attribute.Int("agent.prefix_divergence_at", d.Diverged),
		attribute.Int("agent.prefix_prev_len", d.PrevLen),
		attribute.String("agent.prefix_divergence_context", diag.Truncate(d.Context, 200)),
	)
	span.AddEvent("llm.prefix_divergence", trace.WithAttributes(
		attribute.Int("offset", d.Diverged),
		attribute.String("context", diag.Truncate(d.Context, 4096)),
	))
}
