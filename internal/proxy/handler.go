package proxy

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/config"
)

// Handler — хендлер POST /v1/chat/completions. Зависимости (апстрим,
// коррелятор) инъектируются, чтобы можно было тестировать без живого DeepSeek.
type Handler struct {
	cfg      *config.Config
	upstream *upstream
	conv     *correlator
}

func NewHandler(cfg *config.Config) *Handler {
	return &Handler{
		cfg:      cfg,
		upstream: newUpstream(cfg),
		conv:     newCorrelator(),
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, (10<<20)+1))
	if err != nil {
		http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	reqCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Один разбор тела: модель, флаг стрима и сообщения.
	req, err := parseChatRequest(body)
	if err != nil {
		log.Printf("json unmarshal error: %v, body size=%d bytes", err, len(body))
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	model := req.Model
	if model == "" {
		model = h.cfg.Model
	}
	log.Printf("request: model=%s stream=%v (%d bytes)", model, req.Stream, len(body))

	// Склейка последовательных вызовов одного разговора: история
	// следующего запроса содержит историю предыдущего, ищем префикс.
	// Если StitchTraces выключен — каждый запрос остаётся отдельным трейсом.
	var info callInfo
	prefixLen := 0
	known := false
	if h.cfg.StitchTraces {
		info, prefixLen, known = h.conv.findParent(req.Messages)
	}

	startCtx := reqCtx
	if known {
		// Продолжаем трейс прошлого вызова: все спаны лягут в одну ветку.
		startCtx = trace.ContextWithSpanContext(reqCtx, info.parent)
	}

	ctx, span := openSpan(startCtx, model, req.Stream)
	defer span.End()
	writeTraceID(span, h.cfg.TraceIDFile)
	// input.value — только новые сообщения после найденного префикса:
	// при склейке это «что изменилось за ход», при новом трейсе или выключенной
	// склейке (prefixLen=0) — полная история, как раньше.
	inputValue := string(body)
	if prefixLen > 0 {
		if d := encodeMessages(req.Messages[prefixLen:]); d != "" {
			inputValue = d
		}
	}
	span.SetAttributes(
		attribute.String("input.value", truncate(inputValue, 4096)),
		attribute.String("input.mime_type", "application/json"),
	)

	sessionID := applySessionAttrs(span, info)

	if h.cfg.StitchTraces {
		h.conv.store(req.Messages, span.SpanContext(), sessionID, info.step+1)
		if known {
			log.Printf("[correlator] session=%s step=%d prefix=%d parent=%s",
				sessionID, info.step+1, prefixLen, info.parent.SpanID().String())
			// Tool-ответы из истории: аннотации вынесены в annotateToolResults.
			annotateToolResults(span, req.Messages[prefixLen:], h.conv)
		} else {
			log.Printf("[correlator] session=%s step=1 new trace", sessionID)
		}
	} else {
		log.Printf("[correlator] disabled — session=%s step=1 new trace", sessionID)
	}

	resp, err := h.upstream.forward(ctx, r, body)
	if err != nil {
		if errors.Is(err, errBuildRequest) {
			log.Printf("build upstream request: %v", err)
			http.Error(w, "build request: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if r.Context().Err() != nil {
			log.Printf("client disconnected, upstream request aborted")
			return
		}
		log.Printf("upstream error: %v", err)
		span.RecordError(err)
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	copyHeaders(w.Header(), resp.Header)

	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		streamResponse(ctx, w, resp, cancel, h.conv)
		return
	}

	if err := h.handleNonStream(w, resp, span); err != nil {
		log.Printf("read non-stream response: %v", err)
	}
}
