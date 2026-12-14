package token

// ToolCall — вызов инструмента, собранный из стриминговых дельт.
type ToolCall struct {
	Index     int    `json:"index"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCallCollector накапливает tool_calls из потока дельт.
type ToolCallCollector struct {
	calls map[int]*ToolCall
	order []int
}

func NewToolCallCollector() *ToolCallCollector {
	return &ToolCallCollector{calls: make(map[int]*ToolCall)}
}

// Feed принимает один разобранный чанк и досыпает свои дельты в накопитель.
func (c *ToolCallCollector) Feed(ch *sseChunk) {
	for _, choice := range ch.Choices {
		for _, d := range choice.Delta.ToolCalls {
			tc, ok := c.calls[d.Index]
			if !ok {
				tc = &ToolCall{Index: d.Index}
				c.calls[d.Index] = tc
				c.order = append(c.order, d.Index)
			}
			if d.ID != "" {
				tc.ID = d.ID
			}
			if d.Function.Name != "" {
				tc.Name += d.Function.Name // имя тоже может прийти кусками
			}
			tc.Arguments += d.Function.Arguments // аргументы всегда кусками
		}
	}
}

// Calls возвращает вызовы в порядке следования индексов.
func (c *ToolCallCollector) Calls() []ToolCall {
	out := make([]ToolCall, 0, len(c.order))
	for _, i := range c.order {
		out = append(out, *c.calls[i])
	}
	return out
}
