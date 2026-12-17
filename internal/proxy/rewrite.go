package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// errClientWrite — запись клиенту оборвалась (агент ушёл): надо рвать апстрим.
var errClientWrite = errors.New("client write failed")

// maxBufferedToolCalls — страховка от неограниченного роста буфера tool_calls.
const maxBufferedToolCalls = 8 << 20

// fixStreamChunk — минимальная форма SSE-чанка, нужная для переписывания tool_calls.
type fixStreamChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			ToolCalls []fixToolDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
}

type fixToolDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// pendingCall — tool_call, накопленный из стримовых дельт.
type pendingCall struct {
	choiceIdx int
	toolIdx   int
	id        string
	name      string
	arguments string
}

// sseFixer читает SSE-поток апстрима и отдаёт два потока:
//   - client — агенту, с починенными голыми glob в tool_calls;
//   - stats  — токен-счётчику, исходный поток байт в байт.
type sseFixer struct {
	client  io.Writer
	stats   io.Writer
	flusher http.Flusher
	span    trace.Span
	enabled bool
	start   time.Time
	ttft    time.Duration

	calls          map[string]*pendingCall
	order          []string
	rawEvents      [][]byte
	pendingChoices map[int]bool
	done           map[int]bool
	bufferedBytes  int
	overflow       bool
}

func newSSEFixer(client, stats io.Writer, flusher http.Flusher, span trace.Span, enabled bool, start time.Time) *sseFixer {
	return &sseFixer{
		client:         client,
		stats:          stats,
		flusher:        flusher,
		span:           span,
		enabled:        enabled,
		start:          start,
		calls:          make(map[string]*pendingCall),
		pendingChoices: make(map[int]bool),
		done:           make(map[int]bool),
	}
}

// Run читает SSE-поток из src до конца и прогоняет его через фиксер.
// Возвращает TTFT и первую ошибку (чтения или записи клиенту).
func (f *sseFixer) Run(src io.Reader) (time.Duration, error) {
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20) // tool_calls-чанки бывают большими

	var data bytes.Buffer
	var rawEvent bytes.Buffer

	process := func() error {
		raw := rawEvent.Bytes()
		payload := strings.TrimSpace(data.String())
		data.Reset()
		rawEvent.Reset()

		if payload == "" {
			// Пустое событие: комментарий/keep-alive пробрасываем, чистую пустоту — нет.
			if len(bytes.TrimSpace(raw)) > 0 {
				if err := f.writeStats(raw); err != nil {
					return err
				}
				if err := f.writeClient(raw); err != nil {
					return f.clientErr(err)
				}
			}
			return nil
		}

		if payload == "[DONE]" {
			if err := f.flush(); err != nil {
				return err
			}
			if err := f.writeStats(raw); err != nil {
				return err
			}
			if err := f.writeClient(raw); err != nil {
				return f.clientErr(err)
			}
			f.flushClient()
			return io.EOF
		}

		return f.handleChunk(payload, raw)
	}

	for sc.Scan() {
		line := sc.Text()
		rawEvent.WriteString(line)
		rawEvent.WriteByte('\n')
		if line == "" { // конец события
			if err := process(); err != nil {
				if errors.Is(err, io.EOF) {
					return f.ttft, nil
				}
				return f.ttft, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // комментарий/keep-alive уже в rawEvent, в data не попадает
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimPrefix(v, " "))
			data.WriteByte('\n')
		}
	}

	// Хвост: последнее событие могло не закрыться пустой строкой.
	if err := process(); err != nil {
		if errors.Is(err, io.EOF) {
			return f.ttft, nil
		}
		return f.ttft, err
	}
	// EOF без [DONE]: отдаём накопленное как страховка.
	if err := f.flush(); err != nil {
		return f.ttft, err
	}
	if err := sc.Err(); err != nil {
		return f.ttft, err
	}
	return f.ttft, nil
}

// handleChunk обрабатывает одно разобранное SSE-событие.
func (f *sseFixer) handleChunk(payload string, raw []byte) error {
	if !f.enabled {
		// Флаг выключен — полный passthrough: не парсим, не буферизуем.
		if err := f.writeStats(raw); err != nil {
			return err
		}
		if err := f.writeClient(raw); err != nil {
			return f.clientErr(err)
		}
		f.flushClient()
		return nil
	}

	var ch fixStreamChunk
	if err := json.Unmarshal([]byte(payload), &ch); err != nil {
		return nil // битый чанк пропускаем, стрим не валим
	}

	hasToolCalls := false
	for _, c := range ch.Choices {
		if len(c.Delta.ToolCalls) > 0 {
			hasToolCalls = true
			for _, d := range c.Delta.ToolCalls {
				f.addDelta(c.Index, d)
			}
		}
		if c.FinishReason != nil && *c.FinishReason == "tool_calls" {
			f.done[c.Index] = true
		}
	}

	if hasToolCalls {
		// stats получает исходные байты сразу; клиенту — после завершения вызова.
		if err := f.writeStats(raw); err != nil {
			return err
		}
		f.rawEvents = append(f.rawEvents, append([]byte(nil), raw...))
		f.bufferedBytes += len(raw)
		if f.bufferedBytes > maxBufferedToolCalls {
			f.overflow = true
		}
		return nil
	}

	// Не tool_call-событие: сначала отдаём накопленные вызовы, затем само событие.
	if err := f.maybeFlush(); err != nil {
		return err
	}
	if err := f.writeStats(raw); err != nil {
		return err
	}
	if err := f.writeClient(raw); err != nil {
		return f.clientErr(err)
	}
	f.flushClient()
	return nil
}

func (f *sseFixer) addDelta(choiceIdx int, d fixToolDelta) {
	if f.overflow {
		return
	}
	key := strconv.Itoa(choiceIdx) + ":" + strconv.Itoa(d.Index)
	pc, ok := f.calls[key]
	if !ok {
		pc = &pendingCall{choiceIdx: choiceIdx, toolIdx: d.Index}
		f.calls[key] = pc
		f.order = append(f.order, key)
	}
	if d.ID != "" {
		pc.id = d.ID
	}
	if d.Function.Name != "" {
		pc.name += d.Function.Name // имя тоже может прийти кусками
	}
	pc.arguments += d.Function.Arguments
	f.pendingChoices[choiceIdx] = true
	f.bufferedBytes += len(d.Function.Name) + len(d.Function.Arguments)
	if f.bufferedBytes > maxBufferedToolCalls {
		f.overflow = true
	}
}

// maybeFlush отдаёт накопленные tool_calls, когда все ожидающие вызовы
// получили finish_reason=="tool_calls".
func (f *sseFixer) maybeFlush() error {
	if len(f.order) == 0 {
		return nil
	}
	for idx := range f.pendingChoices {
		if !f.done[idx] {
			return nil
		}
	}
	return f.flush()
}

// flush отдаёт клиенту накопленные tool_calls: починенные, если есть что
// чинить, иначе — исходные байты как были.
func (f *sseFixer) flush() error {
	if len(f.order) == 0 {
		return nil
	}
	defer f.reset()

	if f.overflow {
		return f.replayRaw()
	}

	fixed := make(map[string]string, len(f.order))
	type repair struct {
		name  string
		fixes []fixArg
	}
	var repairs []repair
	anyFix := false

	for _, key := range f.order {
		pc := f.calls[key]
		out, fixes := fixBareGlobArgs(pc.arguments)
		if len(fixes) > 0 {
			fixed[key] = out
			repairs = append(repairs, repair{name: pc.name, fixes: fixes})
			anyFix = true
		}
	}

	if !anyFix {
		return f.replayRaw()
	}

	for _, key := range f.order {
		pc := f.calls[key]
		args := pc.arguments
		if out, ok := fixed[key]; ok {
			args = out
		}
		if err := f.writeCall(pc, args); err != nil {
			return err
		}
	}
	for _, r := range repairs {
		annotateRepairedToolCalls(f.span, r.name, r.fixes)
	}
	f.flushClient()
	return nil
}

func (f *sseFixer) replayRaw() error {
	for _, raw := range f.rawEvents {
		if err := f.writeClient(raw); err != nil {
			return f.clientErr(err)
		}
	}
	f.flushClient()
	return nil
}

func (f *sseFixer) reset() {
	f.calls = make(map[string]*pendingCall)
	f.order = f.order[:0]
	f.rawEvents = f.rawEvents[:0]
	f.pendingChoices = make(map[int]bool)
	f.done = make(map[int]bool)
	f.bufferedBytes = 0
	f.overflow = false
}

type fixOutChunk struct {
	Choices []fixOutChoice `json:"choices"`
}

type fixOutChoice struct {
	Index int         `json:"index"`
	Delta fixOutDelta `json:"delta"`
}

type fixOutDelta struct {
	ToolCalls []fixOutToolCall `json:"tool_calls"`
}

type fixOutToolCall struct {
	Index    int            `json:"index"`
	ID       string         `json:"id,omitempty"`
	Type     string         `json:"type"`
	Function fixOutFunction `json:"function"`
}

type fixOutFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// writeCall отдаёт клиенту один tool_call одним чанком: полный id/name и
// полные (возможно починенные) arguments.
func (f *sseFixer) writeCall(pc *pendingCall, args string) error {
	chunk := fixOutChunk{
		Choices: []fixOutChoice{{
			Index: pc.choiceIdx,
			Delta: fixOutDelta{
				ToolCalls: []fixOutToolCall{{
					Index:    pc.toolIdx,
					ID:       pc.id,
					Type:     "function",
					Function: fixOutFunction{Name: pc.name, Arguments: args},
				}},
			},
		}},
	}
	b, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("data: ")
	buf.Write(b)
	buf.WriteString("\n\n")
	return f.writeClient(buf.Bytes())
}

func (f *sseFixer) writeStats(p []byte) error {
	if f.stats == nil {
		return nil
	}
	if _, err := f.stats.Write(p); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return err
	}
	return nil
}

func (f *sseFixer) writeClient(p []byte) error {
	if f.client == nil {
		return nil
	}
	if _, err := f.client.Write(p); err != nil {
		return err
	}
	if f.ttft == 0 {
		f.ttft = time.Since(f.start)
	}
	return nil
}

func (f *sseFixer) flushClient() {
	if f.flusher != nil {
		f.flusher.Flush()
	}
}

func (f *sseFixer) clientErr(err error) error {
	return fmt.Errorf("%w: %v", errClientWrite, err)
}
