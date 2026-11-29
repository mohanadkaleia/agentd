package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"agentd/internal/llm"
)

// stepNoteRunes is the most a step note keeps of what the model wrote.
const stepNoteRunes = 300

// StepNote is what the worker wrote next to the tool calls of one step: what it was
// about to do and why. It is model-written text, so readers treat it as data.
type StepNote struct {
	Step  int
	At    time.Time
	Tools []string
	Text  string
}

// TranscriptMessage is one stored message of a run with the step it belongs to and when it
// was written. A step is one model reply: the opening messages have step 0, and a tool
// result has the step of the reply that called the tool.
type TranscriptMessage struct {
	Step int
	At   time.Time
	llm.Message
}

// TranscriptMessages returns the messages of a task's latest run, oldest first.
func (r *Runner) TranscriptMessages(ctx context.Context, taskID string) ([]TranscriptMessage, error) {
	rows, err := r.DB.QueryContext(ctx, `SELECT message_json, created_at FROM run_messages
		WHERE run_id = (SELECT id FROM runs WHERE task_id = ? ORDER BY started_at DESC, rowid DESC LIMIT 1)
		ORDER BY seq`, taskID)
	if err != nil {
		return nil, fmt.Errorf("transcript of task %s: %w", taskID, err)
	}
	defer rows.Close()
	var msgs []TranscriptMessage
	step := 0
	for rows.Next() {
		var body string
		var at int64
		if err := rows.Scan(&body, &at); err != nil {
			return nil, fmt.Errorf("transcript of task %s: %w", taskID, err)
		}
		m := TranscriptMessage{At: time.UnixMilli(at)}
		if err := json.Unmarshal([]byte(body), &m.Message); err != nil {
			return nil, fmt.Errorf("transcript of task %s: %w", taskID, err)
		}
		if m.Role == llm.RoleAssistant {
			step++
		}
		m.Step = step
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("transcript of task %s: %w", taskID, err)
	}
	return msgs, nil
}

// StepNotes returns the notes of a task's latest run, oldest first. A step that called
// no tool (the final summary) or wrote no text has no note.
func (r *Runner) StepNotes(ctx context.Context, taskID string) ([]StepNote, error) {
	msgs, err := r.TranscriptMessages(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("step notes: %w", err)
	}
	var notes []StepNote
	for _, m := range msgs {
		text := oneLine(m.Content, stepNoteRunes)
		if m.Role != llm.RoleAssistant || len(m.ToolCalls) == 0 || text == "" {
			continue
		}
		note := StepNote{Step: m.Step, At: m.At, Text: text}
		for _, c := range m.ToolCalls {
			note.Tools = append(note.Tools, c.Name)
		}
		notes = append(notes, note)
	}
	return notes, nil
}

// oneLine joins the words of s with single spaces and keeps at most limit characters,
// ending a cut text with "…".
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if rs := []rune(s); len(rs) > limit {
		return string(rs[:limit-1]) + "…"
	}
	return s
}
