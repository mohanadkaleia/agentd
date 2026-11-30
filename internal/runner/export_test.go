package runner

import (
	"context"

	"agentd/internal/tasks"
)

func (r *Runner) DeliverNotes(ctx context.Context, lease tasks.Lease, runID string, seq int) (int, error) {
	return r.deliverNotes(ctx, lease, runID, seq)
}

var (
	CutPoint           = cutPoint
	SummaryRequest     = summaryRequest
	ToolCalls          = toolCalls
	UniqueCallIDs      = uniqueCallIDs
	WithoutAgentdLines = withoutAgentdLines
)
