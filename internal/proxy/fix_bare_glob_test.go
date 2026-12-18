package proxy

// -----------------------------------------------------------------------------
// Паттерн интеграционного теста для прокси LLM:
// 1. Вход (агент → прокси): NewRequest + NewRecorder — эмуляция запроса без сети.
//    Позволяет быстро и детерминированно проверять парсинг, middleware, телеметрию.
// 2. Выход (прокси → апстрим): NewServer — реальный TCP-сервер на localhost.
//    Нужен, чтобы проверить реальную работу со стримом (Flush, чанки),
//    а также поведение прокси при потоковой отдаче «битых» tool_calls.
// -----------------------------------------------------------------------------

// go test ./internal/proxy/ -run TestFixBareGlob -v

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"llm.agent.proxy/internal/config"
)

// --- Точка адаптации --------------------------------------------------------

func newFixGlobHandler(t *testing.T, upstreamURL string, fixBareGlob bool) http.Handler {
	t.Helper()

	cfg := &config.Config{
		UpstreamURL: upstreamURL,
		APIKey:      "test",
		Model:       "deepseek-chat",
		FixBareGlob: fixBareGlob,
		// Phoenix в тестах не нужен: пустой эндпоинт → ветка "telemetry disabled".
		// TraceIDFile нужен, потому что хендлер пишет туда trace id.
		TraceIDFile: filepath.Join(t.TempDir(), "trace_id.txt"),
	}
	// conv — глобальный коррелятор пакета: сбрасываем, чтобы тесты не
	// склеивались друг с другом по совпадению одинаковых запросов.
	conv = newCorrelator()
	return NewHandler(cfg)
}

// --- Мок-апстрим ------------------------------------------------------------

// Отдаёт SSE-поток: tool_call приходит дельтами, аргументы нарочно разрезаны
// посередине ("*." + "js\"") — прокси обязан собрать их в буфер, починить голый
// glob и отдать агенту уже собранные.
func mockStreamUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	chunks := []string{
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-chat","choices":[{"index":0,"delta":{"role":"assistant","content":null},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-chat","choices":[{"index":0,"delta":{"content":"Looking for TODOs…"},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"grep_files","arguments":""}}]},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"include\":[\"*."}}]},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"js\"],\"pattern\":\"TODO\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-chat","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`,
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for _, c := range chunks {
			// nolint:errcheck — тестовый мок
			_, _ = w.Write([]byte("data: " + c + "\n\n"))
			if fl != nil {
				fl.Flush()
			}
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
}

// Отдаёт обычный (не-стримовый) ответ с той же кривой tool_call.
func mockNonStreamUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	body := `{"id":"c2","object":"chat.completion","model":"deepseek-chat","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"grep_files","arguments":"{\"include\":[\"*.js\"],\"pattern\":\"TODO\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// nolint:errcheck — тестовый мок
		_, _ = w.Write([]byte(body))
	}))
}

// --- Разбор ответа ----------------------------------------------------------

type toolCallDelta struct {
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chunkDelta struct {
	ToolCalls []toolCallDelta `json:"tool_calls"`
	Content   string          `json:"content"`
}

type streamChunk struct {
	Choices []struct {
		Delta chunkDelta `json:"delta"`
	} `json:"choices"`
}

type toolArgs struct {
	Include []string `json:"include"`
	Pattern string   `json:"pattern"`
}

// readStream склеивает из SSE-ответа полный content и аргументы первого
// tool_call. Буфер увеличен намеренно — у стримов бывают длинные строки.
func readStream(t *testing.T, body string) (content string, args toolArgs) {
	t.Helper()

	var argsBuf strings.Builder
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			break
		}
		var ch streamChunk
		if err := json.Unmarshal([]byte(payload), &ch); err != nil {
			t.Fatalf("bad SSE chunk %q: %v", payload, err)
		}
		for _, c := range ch.Choices {
			content += c.Delta.Content
			for _, tc := range c.Delta.ToolCalls {
				argsBuf.WriteString(tc.Function.Arguments)
			}
		}
	}
	if argsBuf.Len() > 0 {
		if err := json.Unmarshal([]byte(argsBuf.String()), &args); err != nil {
			t.Fatalf("bad assembled tool args %q: %v", argsBuf.String(), err)
		}
	}
	return content, args
}

// --- Сами тесты -------------------------------------------------------------

func doFixGlobRequest(t *testing.T, h http.Handler, stream bool) string {
	t.Helper()

	body := `{"model":"deepseek-chat","stream":` + boolJSON(stream) +
		`,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer proxy-local")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

func boolJSON(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestFixBareGlobStream(t *testing.T) {
	up := mockStreamUpstream(t)
	defer up.Close()

	_, args := readStream(t, doFixGlobRequest(t, newFixGlobHandler(t, up.URL, true), true))

	if len(args.Include) != 1 || args.Include[0] != "./*.js" {
		t.Fatalf("include = %v, want [\"./*.js\"] — голый glob не починен", args.Include)
	}
	if args.Pattern != "TODO" {
		t.Fatalf("pattern = %q, want \"TODO\" — соседние поля затронуты", args.Pattern)
	}
}

func TestFixBareGlobOffPassthrough(t *testing.T) {
	up := mockStreamUpstream(t)
	defer up.Close()

	_, args := readStream(t, doFixGlobRequest(t, newFixGlobHandler(t, up.URL, false), true))

	if len(args.Include) != 1 || args.Include[0] != "*.js" {
		t.Fatalf("include = %v, want [\"*.js\"] — FixBareGlob=false должен быть чистым passthrough", args.Include)
	}
}

func TestFixBareGlobNonStream(t *testing.T) {
	up := mockNonStreamUpstream(t)
	defer up.Close()

	var out struct {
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
	if err := json.Unmarshal([]byte(doFixGlobRequest(t, newFixGlobHandler(t, up.URL, true), false)), &out); err != nil {
		t.Fatalf("decode non-stream body: %v", err)
	}
	if len(out.Choices) == 0 || len(out.Choices[0].Message.ToolCalls) == 0 {
		t.Fatal("no tool_calls in response")
	}
	var args toolArgs
	if err := json.Unmarshal([]byte(out.Choices[0].Message.ToolCalls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("bad arguments: %v", err)
	}
	if len(args.Include) != 1 || args.Include[0] != "./*.js" {
		t.Fatalf("include = %v, want [\"./*.js\"]", args.Include)
	}
}
