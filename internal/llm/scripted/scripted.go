package scripted

import (
	"context"

	"agentd/internal/llm"
)

type Provider func(req llm.Request) llm.Message

func (p Provider) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	msg := p(req)
	msg.Role = llm.RoleAssistant
	return llm.Response{Message: msg, StopReason: stopReason(msg)}, nil
}

func stopReason(msg llm.Message) llm.StopReason {
	if len(msg.ToolCalls) > 0 {
		return llm.StopToolUse
	}
	return llm.StopEnd
}
