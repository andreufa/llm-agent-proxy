// Package token считает токены в SSE-потоке OpenAI-совместимого API.
package token

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Usage — то, что удаётся посчитать. Если upstream прислал usage в последнем
// чанке (stream_options.include_usage=true), используются его числа и
// Estimated=false. Иначе счёт приблизительный: 1 «токен» ≈ 4 байта UTF-8.
type Usage struct {
	PromptTokens          int
	CompletionTokens      int
	TotalTokens           int
	PromptCacheHitTokens  int
	PromptCacheMissTokens int
	Estimated             bool
	FinishReason          string
	Chunks                int
}

// sseChunk — минимальная форма чанка, нужная для подсчёта.
type sseChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens          int `json:"prompt_tokens"`
		CompletionTokens      int `json:"completion_tokens"`
		TotalTokens           int `json:"total_tokens"`
		PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens"`
		PromptCacheMissTokens int `json:"prompt_cache_miss_tokens"`
	} `json:"usage"`
}

// ChunkSink получает каждый успешно разобранный чанк потока.
// Sink'и вызываются в той же горутине, что и парсер, — синхронизация не нужна.
type ChunkSink interface {
	Feed(ch *sseChunk)
}

// CountSSE читает SSE-поток и считает токены отдачи.
//
// События разбираются по спецификации: данные — все подряд идущие строки
// "data: " до пустой строки; поток заканчивается на "data: [DONE]".
// Комментарии (":" prefix), поля event/id/retry игнорируются.
//
// Ошибки: io.ErrUnexpectedEOF — поток оборвался без [DONE] (Usage всё равно
// возвращается), прочие — ошибки чтения. Поток не буферизуется сверх буфера
// сканера, поэтому функцию можно вклеивать в tee при стриминге клиенту.
func CountSSE(r io.Reader, sinks ...ChunkSink) (Usage, error) {
	var (
		u        Usage
		usageSet bool
		data     bytes.Buffer
	)

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20) // tool_calls-чанки бывают большими

	flush := func() error {
		raw := strings.TrimSpace(data.String())
		data.Reset()
		if raw == "" {
			return nil
		}
		if raw == "[DONE]" {
			return io.EOF
		}
		var ch sseChunk
		if err := json.Unmarshal([]byte(raw), &ch); err != nil {
			return nil // битый чанк пропускаем, стрим не валим
		}
		for _, s := range sinks {
			s.Feed(&ch)
		}
		u.Chunks++
		for _, c := range ch.Choices {
			u.CompletionTokens += estimateTokens(c.Delta.Content) + estimateTokens(c.Delta.Reasoning)
			// Вызовы инструментов тоже расходуют токены: имя + аргументы.
			for _, tc := range c.Delta.ToolCalls {
				u.CompletionTokens += estimateTokens(tc.Function.Name) + estimateTokens(tc.Function.Arguments)
			}
			if c.FinishReason != nil {
				u.FinishReason = *c.FinishReason
			}
		}
		if ch.Usage != nil {
			u.PromptTokens = ch.Usage.PromptTokens
			u.CompletionTokens = ch.Usage.CompletionTokens
			u.TotalTokens = ch.Usage.TotalTokens
			u.PromptCacheHitTokens = ch.Usage.PromptCacheHitTokens
			u.PromptCacheMissTokens = ch.Usage.PromptCacheMissTokens
			usageSet = true
		}
		return nil
	}

	for sc.Scan() {
		line := sc.Text()
		if line == "" { // конец события
			if err := flush(); errors.Is(err, io.EOF) {
				return finalize(u, usageSet), nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // комментарий / keep-alive
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimPrefix(v, " "))
			data.WriteByte('\n')
		}
	}
	if err := flush(); errors.Is(err, io.EOF) {
		return finalize(u, usageSet), nil
	}
	if err := sc.Err(); err != nil {
		return finalize(u, usageSet), err
	}
	return finalize(u, usageSet), io.ErrUnexpectedEOF
}

func finalize(u Usage, usageSet bool) Usage {
	if !usageSet {
		u.Estimated = true
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return u
}

// estimateTokens — грубая оценка: 4 байта на токен, минимум 1 на непустую строку.
func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	n := (len(s) + 3) / 4
	if n == 0 {
		n = 1
	}
	return n
}
