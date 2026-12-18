package proxy

import (
	"encoding/json"

	"llm.agent.proxy/internal/token"
)

// streamStats — результат подсчёта стрима: токены и вызовы инструментов.
type streamStats struct {
	token.Usage
	ToolCalls []token.ToolCall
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
