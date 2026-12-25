package proxy

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"llm.agent.proxy/internal/config"
	"llm.agent.proxy/internal/diag"
	"llm.agent.proxy/internal/metrics"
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
	start := time.Now()

	// Метрики запроса: статус выставляется в каждой ветке выхода,
	// defer инкрементит счётчик и мерит полное время хендлера.
	status := "ok"
	streamLabel := "unknown"
	defer func() {
		metrics.Requests.WithLabelValues(streamLabel, status).Inc()
		metrics.RequestDuration.Observe(time.Since(start).Seconds())
	}()

	body, err := io.ReadAll(io.LimitReader(r.Body, (10<<20)+1))
	if err != nil {
		status = "bad_request"
		http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	reqCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Один разбор тела: модель, флаг стрима и сообщения.
	req, err := parseChatRequest(body)
	if err != nil {
		status = "bad_request"
		log.Printf("json unmarshal error: %v, body size=%d bytes", err, len(body))
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	streamLabel = strconv.FormatBool(req.Stream)
	model := req.Model
	if model == "" {
		model = h.cfg.Model
	}
	log.Printf("request: model=%s stream=%v (%d bytes)", model, req.Stream, len(body))

	// Диагностика: где текущий запрос расходится с предыдущим (любой сессии).
	if prevLen, idx, ok := diag.DiffLastRequest(body); ok {
		diag.LogXDiff(prevLen, idx, len(body), diag.ContextAround(body, idx))
	}

	// Диагностика: какое сообщение расходится после канонизации.
	if mi, prevRaw, curRaw, ok := diffCanonicalMessages(req.Messages); ok {
		diag.LogCanonicalDiff(mi, len(req.Messages), canonicalMessage(prevRaw), canonicalMessage(curRaw))
	}

	// Склейка последовательных вызовов одного разговора: история
	// следующего запроса содержит историю предыдущего, ищем префикс.
	info, prefixLen, known := h.conv.findParent(req.Messages)
	diag.LogPrefixCheck(info.session, info.step+1, known, prefixLen, info.parent.SpanID().String())

	startCtx := reqCtx
	if known {
		// Продолжаем трейс прошлого вызова: все спаны лягут в одну ветку.
		startCtx = trace.ContextWithSpanContext(reqCtx, info.parent)
	}

	ctx, span := openSpan(startCtx, model, req.Stream)
	defer span.End()
	writeTraceID(span, h.cfg.TraceIDFile)
	// input.value — только новые сообщения после найденного префикса:
	// при склейке это «что изменилось за ход», при новом трейсе (prefixLen=0)
	// — полная история, как раньше.
	inputValue := string(body)
	if prefixLen > 0 {
		if d := encodeMessages(req.Messages[prefixLen:]); d != "" {
			inputValue = d
		}
	}
	span.SetAttributes(
		attribute.String("input.value", diag.Truncate(inputValue, 4096)),
		attribute.String("input.mime_type", "application/json"),
	)

	sessionID := applySessionAttrs(span, info)
	h.conv.store(req.Messages, span.SpanContext(), sessionID, info.step+1)

	recordPrefixDivergence(span, sessionID, body)

	// Tool-ответы из истории: аннотации вынесены в annotateToolResults.
	if known {
		annotateToolResults(span, req.Messages[prefixLen:], h.conv)
	}

	resp, err := h.upstream.forward(ctx, r, body)
	if err != nil {
		if errors.Is(err, errBuildRequest) {
			status = "build_error"
			log.Printf("build upstream request: %v", err)
			http.Error(w, "build request: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if r.Context().Err() != nil {
			status = "client_gone"
			log.Printf("client disconnected, upstream request aborted")
			return
		}
		status = "upstream_error"
		log.Printf("upstream error: %v", err)
		span.RecordError(err)
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	copyHeaders(w.Header(), resp.Header)

	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		streamResponse(ctx, w, resp, cancel, start, h.conv, h.cfg.FixBareGlob)
		return
	}

	if err := h.handleNonStream(w, resp, span, start); err != nil {
		status = "upstream_error"
		log.Printf("read non-stream response: %v", err)
	}
}
