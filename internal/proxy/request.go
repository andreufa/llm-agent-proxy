package proxy

import (
	"encoding/json"

	"llm.agent.proxy/internal/token"
)

// streamStats — результат подсчёта стрима: токены, вызовы инструментов
// и накопленный текст ответа (для output.value).
type streamStats struct {
	token.Usage
	ToolCalls []token.ToolCall
	Output    string
}

// chatRequest — разобранное тело запроса; парсится один раз за запрос.
type chatRequest struct {
	Model    string            `json:"model"`
	Stream   bool              `json:"stream"`
	Messages []json.RawMessage `json:"messages"`
}

// parseChatRequest разбирает тело запроса. Возвращает ошибку unmarshal
// как есть — хендлер сам решает, как её отдать.
func parseChatRequest(body []byte) (chatRequest, error) {
	var req chatRequest
	err := json.Unmarshal(body, &req)
	return req, err
}

// encodeMessages сериализует срез сообщений в компактный JSON для input.value.
// json.RawMessage при маршалинге отдаётся как готовый JSON, поэтому получается
// валидный массив без повторного парсинга. Пустой результат — признак ошибки,
// чтобы вызывающий мог откатиться на сырое тело запроса.
func encodeMessages(msgs []json.RawMessage) string {
	if len(msgs) == 0 {
		return "[]" // nil-срез json.Marshal отдал бы как null
	}
	b, err := json.Marshal(msgs)
	if err != nil {
		return ""
	}
	return string(b)
}
