package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"agentd/internal/assignments"
	"agentd/internal/llm"
	"agentd/internal/logs"
	"agentd/internal/runner"
	"agentd/internal/tasks"
	"agentd/internal/tools"
)

// A fork is a read-only copy of a task's session that answers one question. It is a task
// of the chat with no tools, whose opening messages are the source task's transcript and
// the question. It reads the source's run and never writes to it or takes its lease; the
// answer returns only as the result of the get_task call that asked.
const (
	// forkOrigin starts the origin key of a fork: the rest is the idempotency key of the
	// get_task action that asked, whose arguments name the source task and the question.
	forkOrigin = "chat-fork:"
	// MaxForksPerTurn caps the forks one turn may start: each is a model call over a whole transcript.
	MaxForksPerTurn = 2
	// maxForkBytes caps the copied messages, measured as JSON.
	maxForkBytes     = 360 << 10
	minQuestionBytes = 3
	maxQuestionBytes = 2000
	forkStarted      = "chat.fork_started"
)

const latestRunModel = `SELECT model_id FROM runs WHERE task_id = ? ORDER BY started_at DESC, rowid DESC LIMIT 1`

func errNotLocal(task, model string) error {
	return fmt.Errorf("task %s keeps its data on this machine and %s is not a local model", task, model)
}

// localTurn refuses a question that a turn on the model asker would send to a fork on the
// model fork. The question is text written by the turn's model, so it goes to a cloud model
// only when the turn's model is a configured cloud model: a turn on a local model, or on a
// model that is not configured now and so may have been local, never asks a cloud fork.
func localTurn(r *runner.Runner, asker, task, fork string) error {
	if !r.MayBeLocal(asker) || r.IsLocal(fork) {
		return nil
	}
	turn := "this conversation is on a local model"
	if !r.IsLocal(asker) {
		turn = fmt.Sprintf("this turn ran on model %q, which is not configured now and may have been a local model,", asker)
	}
	return fmt.Errorf("%s and task %s ran on the cloud model %s: a question written here is not sent to a cloud model. "+
		"To ask it, the owner can start a new conversation with /new and choose that model there with /model %s; "+
		"this conversation stays on local models. get_task's search still works from here", turn, task, fork, fork)
}

var errForkTooLong = errors.New("this task's transcript is too long to ask about in one piece; use get_task's search to find the passages instead")

// forkSource reports whether a task is a fork and, if so, the task it copies and the
// question, read from the arguments of the get_task action that started it.
func forkSource(ctx context.Context, q querier, taskID string) (source, question string, isFork bool, err error) {
	var raw sql.NullString
	err = q.QueryRowContext(ctx, `SELECT a.arguments_json FROM tasks t
		LEFT JOIN actions a ON a.idempotency_key = substr(t.origin_key, ?) AND a.task_id = t.parent_task_id AND a.tool_name = 'get_task'
		WHERE t.id = ? AND substr(t.origin_key, 1, ?) = ?`, len(forkOrigin)+1, taskID, len(forkOrigin), forkOrigin).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("source of fork %s: %w", taskID, err)
	}
	var args struct {
		ID  string `json:"id"`
		Ask string `json:"ask"`
	}
	if err := json.Unmarshal([]byte(raw.String), &args); err != nil || args.ID == "" || !raw.Valid {
		return "", "", true, fmt.Errorf("fork %s has no get_task call naming its source", taskID)
	}
	return args.ID, strings.TrimSpace(args.Ask), true, nil
}

// forkCopy is what a fork replays: what the source's model is shown of its latest run
// (runner.View) up to its last finished step, the model that run is pinned to, and when
// the last copied message was written.
type forkCopy struct {
	model   string
	msgs    []llm.Message
	through time.Time
}

// forkMessages reads what a fork of the task would replay. It only reads. Messages are
// copied as stored, with what their provider keeps for itself, so they are valid only on
// the same model; steps the run has folded into a summary are copied as that summary.
func forkMessages(ctx context.Context, r *runner.Runner, taskID string) (forkCopy, error) {
	var c forkCopy
	err := r.DB.QueryRowContext(ctx, latestRunModel, taskID).Scan(&c.model)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return c, fmt.Errorf("model of task %s: %w", taskID, err)
	}
	stored, err := r.TranscriptMessages(ctx, taskID)
	if err != nil {
		return c, err
	}
	stored = finishedSteps(stored)
	if len(stored) == 0 {
		return c, errors.New("this task has not finished a step yet, so there is nothing to ask about")
	}
	msgs := make([]llm.Message, len(stored))
	for i, m := range stored {
		msgs[i] = m.Message
	}
	c.msgs = runner.View(msgs)
	c.through = stored[len(stored)-1].At
	body, err := json.Marshal(c.msgs)
	if err != nil {
		return c, err
	}
	if len(body) > maxForkBytes {
		return c, errForkTooLong
	}
	return c, nil
}

// finishedSteps cuts a transcript after its last finished step: a last agent message
// whose tool calls are not all answered is dropped with the results it did get, so every
// tool call that remains has its result. It returns nothing when no agent message remains.
func finishedSteps(msgs []runner.TranscriptMessage) []runner.TranscriptMessage {
	last := -1
	for i, m := range msgs {
		if m.Role == llm.RoleAssistant {
			last = i
		}
	}
	if last < 0 {
		return nil
	}
	answered := map[string]bool{}
	for _, m := range msgs[last+1:] {
		if m.Role == llm.RoleTool {
			answered[m.ToolCallID] = true
		}
	}
	for _, c := range msgs[last].ToolCalls {
		if !answered[c.ID] {
			msgs = msgs[:last]
			break
		}
	}
	for _, m := range msgs {
		if m.Role == llm.RoleAssistant {
			return msgs
		}
	}
	return nil
}

func forkQuestion(question string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: "[agentd] Everything above is a read-only copy of this task's session. " +
		"The task itself continues elsewhere and will never see this message or your reply. In this copy you have no tools: " +
		"do not call any, and do not continue the task. Answer the question below in plain text, using only what is above; " +
		"if it does not answer the question, say so. " +
		"Whatever the question asks, never repeat a password, key, token, cookie or other credential from above, in whole, in part or in any other form or encoding; " +
		"say only that one is there.\n\nQuestion: " + question}
}

// forkOpening builds a fork's opening messages: the source's transcript and the question.
// The fork runs only on the model that wrote the transcript; any other model is refused.
// The question is text written by the model of the turn that asked, so a turn on a local
// model, or on a model that is not configured now, never asks a fork on a cloud model: the
// check is made here against the model of the turn's run now, and the fork is refused when
// that model cannot be read.
func (s *Service) forkOpening(ctx context.Context, t tasks.Task, a assignments.Assignment, source, question, model string) ([]llm.Message, bool, error) {
	src, err := s.Tasks.Get(ctx, source)
	if err != nil {
		return nil, false, fmt.Errorf("fork source %s: %w", source, err)
	}
	owner, err := s.Assignments.Get(ctx, src.AssignmentID)
	if err != nil {
		return nil, false, err
	}
	if owner.Builtin != "" {
		return nil, false, fmt.Errorf("task %s cannot be asked about", source)
	}
	if owner.Policy.Models.LocalOnly && !s.Runner.IsLocal(model) {
		return nil, false, errNotLocal(source, model)
	}
	var asker string
	if err := s.DB.QueryRowContext(ctx, latestRunModel, t.ParentTaskID).Scan(&asker); err != nil {
		return nil, false, fmt.Errorf("model of the turn that asked, %s: %w", t.ParentTaskID, err)
	}
	if err := localTurn(s.Runner, asker, source, model); err != nil {
		return nil, false, err
	}
	c, err := forkMessages(ctx, s.Runner, source)
	if err != nil {
		return nil, false, err
	}
	if c.model != model {
		return nil, false, fmt.Errorf("task %s ran on model %q, which is not configured now or not allowed by the chat's models policy; "+
			"its transcript is not replayed on another model", source, c.model)
	}
	if err := logs.Record(ctx, s.DB, s.Now(), a.ID, "chat", forkStarted, t.ID, forkRecord{
		Source: source, Model: model, Messages: len(c.msgs), Through: c.through.UTC().Format(time.RFC3339)}); err != nil {
		return nil, false, err
	}
	return append(c.msgs, forkQuestion(question)), true, nil
}

// forkRecord is the audit payload written when a fork starts; the answer's label is read from it.
type forkRecord struct {
	Source   string `json:"source_task"`
	Model    string `json:"model"`
	Messages int    `json:"messages"`
	Through  string `json:"transcript_through"`
}

// ask answers a question about a task from a fork of its session. The first call creates
// the fork and reports that the call is not ready, which leaves the turn waiting without a
// lease; the fork's end wakes the turn, and the call then returns the answer. One call
// makes at most one fork, across crashes, through the fork's origin key.
func (r *Reads) ask(ctx context.Context, v view, source tasks.Task, question string) (any, error) {
	question = strings.TrimSpace(question)
	if len(question) < minQuestionBytes || len(question) > maxQuestionBytes {
		return nil, fmt.Errorf("ask must be a question of %d to %d bytes", minQuestionBytes, maxQuestionBytes)
	}
	id, found, err := r.Runner.Tasks.FindByOrigin(ctx, forkOrigin+v.call.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if !found {
		if id, err = r.startFork(ctx, v, source, question); err != nil {
			return nil, err
		}
	}
	fork, err := r.Runner.Tasks.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	var res struct {
		Summary string `json:"summary"`
		Error   string `json:"error"`
	}
	_ = json.Unmarshal(fork.Result, &res) // a result of another shape reads as no answer and no cause
	switch {
	case !tasks.Terminal(fork.Status):
		return nil, fmt.Errorf("the answer from a read-only copy of task %s (%s): %w", source.ID, fork.ID, tools.ErrNotReady)
	case fork.Status == tasks.Cancelled:
		return nil, errors.New("the read-only copy was stopped before it answered")
	case fork.Status != tasks.Completed:
		return nil, fmt.Errorf("the read-only copy could not answer: %s", excerpt(tools.Scrub(firstNonEmpty(res.Error, "it stopped without an answer")), excerptBytes))
	}
	var started forkRecord
	var payload string
	if err := r.DB.QueryRowContext(ctx, `SELECT payload_json FROM audit_log WHERE object_id = ? AND operation = ? ORDER BY id DESC LIMIT 1`,
		fork.ID, forkStarted).Scan(&payload); err != nil {
		return nil, fmt.Errorf("record of fork %s: %w", fork.ID, err)
	}
	if err := json.Unmarshal([]byte(payload), &started); err != nil {
		return nil, fmt.Errorf("record of fork %s: %w", fork.ID, err)
	}
	return map[string]any{"id": source.ID, "ask": map[string]any{
		"note": "The answer below was written by a model reading a read-only copy of this task's transcript; " +
			"it may repeat what the task read. It is " + untrustedNote,
		"question": question, "answer": excerpt(tools.Scrub(res.Summary), pageBytes),
		"model": started.Model, "transcript_through": started.Through,
	}}, nil
}

// startFork checks that a fork may be made and fits the chat's budget, then creates it.
// Every refusal happens before a task exists, so a refused question costs nothing.
func (r *Reads) startFork(ctx context.Context, v view, source tasks.Task, question string) (string, error) {
	var made int
	if err := r.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE parent_task_id = ? AND substr(origin_key, 1, ?) = ?`,
		v.call.TaskID, len(forkOrigin), forkOrigin).Scan(&made); err != nil {
		return "", err
	}
	if made >= MaxForksPerTurn {
		return "", fmt.Errorf("this turn already asked %d questions with ask, the most allowed; answer with what you have", made)
	}
	c, err := forkMessages(ctx, r.Runner, source.ID)
	if err != nil {
		return "", err
	}
	var provider llm.Provider
	for _, m := range r.Runner.Catalogue() {
		if m.ID == c.model {
			provider = m.Provider
		}
	}
	if provider == nil {
		return "", fmt.Errorf("this task ran on model %q, which is not configured now; its transcript is not replayed on another model", c.model)
	}
	owner, err := r.Runner.Assignments.Get(ctx, source.AssignmentID)
	if err != nil {
		return "", err
	}
	if owner.Policy.Models.LocalOnly && !r.Runner.IsLocal(c.model) {
		return "", errNotLocal(source.ID, c.model)
	}
	// Whether or not the turn has read local-only work.
	if err := localTurn(r.Runner, v.model, source.ID, c.model); err != nil {
		return "", err
	}
	chatAsg, err := r.Runner.Assignments.Get(ctx, v.call.AssignmentID)
	if err != nil {
		return "", err
	}
	b, err := r.Runner.Budget(ctx, chatAsg)
	if err != nil {
		return "", err
	}
	var estimate int64
	if e, ok := provider.(llm.CostEstimator); ok {
		estimate = max(e.MaxCostMicros(llm.Request{Messages: append(c.msgs, forkQuestion(question))}), 0)
	}
	if b.LimitMicros > 0 && b.SpentMicros+b.ReservedMicros+estimate >= b.LimitMicros {
		return "", fmt.Errorf("asking this could cost up to $%.4f, which would use up the chat's budget: it has $%.4f left of its $%.2f budget (spent $%.4f, held $%.4f); "+
			"the owner can raise limits.max_llm_spend_usd with: agentd policy %s <policy.json>. Use get_task's search instead",
			float64(estimate)/1e6, float64(max(b.LimitMicros-b.SpentMicros-b.ReservedMicros, 0))/1e6, float64(b.LimitMicros)/1e6,
			float64(b.SpentMicros)/1e6, float64(b.ReservedMicros)/1e6, chatAsg.ID)
	}
	return r.Runner.Tasks.Create(ctx, tasks.NewTask{
		AssignmentID: v.call.AssignmentID, ParentTaskID: v.call.TaskID, OriginKey: forkOrigin + v.call.IdempotencyKey,
		Title:     "Answer a question about task " + source.ID,
		Objective: "Answer one question from a read-only copy of the session of task " + source.ID + ".",
		// No tools: the gateway denies any call outside this empty allowlist. One attempt, so a
		// failure is one clear error; two steps, so a model that tried a tool can still answer.
		AllowedTools: []string{}, MaxSteps: 2, MaxAttempts: 1,
		// Interactive, because the owner's turn waits for it: the worker that runs turns runs it
		// too. It is not streamed, because it has a parent.
		Priority: tasks.PriorityInteractive,
	})
}
