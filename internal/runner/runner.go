package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agentd/internal/assignments"
	"agentd/internal/gateway"
	"agentd/internal/llm"
	"agentd/internal/notify"
	"agentd/internal/runner/skills"
	"agentd/internal/state/system"
	"agentd/internal/tasks"
	"agentd/internal/tools"
)

type Runner struct {
	DB          *sql.DB
	Tasks       *tasks.Store
	Assignments *assignments.Store
	Gateway     *gateway.Gateway
	Tools       tools.Registry
	Skills      skills.Registry
	Model       llm.Provider
	ModelID     string
	ModelLocal  bool
	ModelAlias  string
	Fallbacks   []Candidate
	// Tiers maps fast, default and strong to configured models (ids or aliases).
	Tiers map[string]string
	// Chooser supplies owner choices of model kept by the conversation layer.
	Chooser     ModelChooser
	Outbox      *notify.Outbox
	Now         func() time.Time
	LeaseTTL    time.Duration
	MaxSteps    int
	BaseBackoff time.Duration
	ToolWait    time.Duration
	// CompactBytes is the size of a run's request, as JSON, past which its older steps are
	// shown to the model as a stored summary. 0 never summarises.
	CompactBytes int

	MaxRejectedCompletions int
	Housekeeping           func(context.Context) error
	HeartbeatEvery         time.Duration
	// Opener supplies the opening messages of tasks that are not ordinary assignment work,
	// such as conversation turns.
	Opener Opener
	// Deltas receives the text of interactive tasks as the model writes it, when the model
	// can stream. Nothing streamed is stored; the final message is the checkpoint.
	Deltas DeltaSink
	// StreamSilence ends a stream that has sent nothing for this long (default 2 minutes).
	StreamSilence time.Duration

	wakeOnce sync.Once
	wake     chan struct{}
}

// A DeltaSink shows streamed text. Restarted tells it to discard text shown for a task
// whose attempt failed after it began.
type DeltaSink interface {
	Delta(taskID, text string)
	Restarted(taskID string)
}

// An Opener writes the opening messages for the tasks it recognises, in place of the
// assignment's system prompt and the task objective. It is called once, when the task's run
// is created; model is the id of the model the run was resolved to. It returns an error
// wrapping ErrNoOpening when a task it owns can never be opened.
type Opener interface {
	Opening(ctx context.Context, t tasks.Task, a assignments.Assignment, model string) ([]llm.Message, bool, error)
}

// interactivePoll bounds how long a turn written by another process waits to be claimed.
const interactivePoll = 200 * time.Millisecond

// Wake makes the interactive worker look for work now instead of at its next poll.
func (r *Runner) Wake() {
	select {
	case r.wakeup() <- struct{}{}:
	default:
	}
}

func (r *Runner) wakeup() chan struct{} {
	r.wakeOnce.Do(func() { r.wake = make(chan struct{}, 1) })
	return r.wake
}

const (
	rejectedCompletionPrefix = "Completion rejected:"
	maxToolBackoff           = 15 * time.Minute
)

func (r *Runner) RunOnce(ctx context.Context, owner string) (worked bool, err error) {
	return r.runOnce(ctx, owner, r.Tasks.ClaimReady)
}

// RunOnceInteractive runs one task a person is waiting on, if there is one.
func (r *Runner) RunOnceInteractive(ctx context.Context, owner string) (worked bool, err error) {
	return r.runOnce(ctx, owner, r.Tasks.ClaimInteractive)
}

func (r *Runner) runOnce(ctx context.Context, owner string, claim func(context.Context, string, time.Duration) (*tasks.Lease, error)) (worked bool, err error) {
	lease, err := claim(ctx, owner, r.LeaseTTL)
	if err != nil || lease == nil {
		return false, err
	}
	defer func() {
		if p := recover(); p != nil {
			worked, err = true, r.contain(ctx, *lease, p)
		}
	}()
	return true, r.execute(ctx, *lease)
}

// ownerAnswerer is a tool whose result can be the owner's own words.
type ownerAnswerer interface {
	OwnersWords(result string) bool
}

// ownersAnswer reports whether the result of a call of the named tool is the owner's own
// words, so that it is kept word for word when its step is summarised.
func ownersAnswer(registry tools.Registry, name, result string) bool {
	t, ok := registry[name].(ownerAnswerer)
	return ok && t.OwnersWords(result)
}

func (r *Runner) contain(ctx context.Context, lease tasks.Lease, p any) error {
	cause := fmt.Errorf("panic: %v", p)
	stack := debug.Stack()
	task, err := r.Tasks.Get(ctx, lease.TaskID)
	if err != nil {
		return fmt.Errorf("%w\n%s", errors.Join(cause, err), stack)
	}
	return fmt.Errorf("%w\n%s", r.fail(ctx, lease, task, cause), stack)
}

//nolint:gocyclo // the step loop is the task state machine; keeping every release decision in one loop keeps the lease renew/fence order (invariant 14) visible
func (r *Runner) execute(parent context.Context, lease tasks.Lease) error {
	ctx, stopHeartbeat := r.heartbeat(parent, lease)
	defer stopHeartbeat()
	task, err := r.Tasks.Get(ctx, lease.TaskID)
	if err != nil {
		return r.fail(ctx, lease, task, err)
	}
	if _, err := r.Skills.Resolve(task.Skills); err != nil {
		return r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Blocked, Result: map[string]string{"error": err.Error()}})
	}
	rn, err := r.openRun(ctx, task)
	if errors.Is(err, errNoModel) || errors.Is(err, ErrNoOpening) {
		return r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Blocked, Result: map[string]string{"error": err.Error()}})
	}
	if err != nil {
		return r.fail(ctx, lease, task, err)
	}
	if !task.DeadlineAt.IsZero() && !r.Now().Before(task.DeadlineAt) {
		return r.block(ctx, lease, rn.ID, map[string]string{"error": "deadline passed"})
	}
	maxSteps := r.MaxSteps
	if task.MaxSteps > 0 && task.MaxSteps < maxSteps {
		maxSteps = task.MaxSteps
	}
	for {
		if lease, err = r.Tasks.Renew(ctx, lease, r.LeaseTTL); err != nil {
			return err
		}
		msgs, err := r.loadMessages(ctx, rn.ID)
		if err != nil {
			return r.fail(ctx, lease, task, err)
		}
		if len(msgs) < 2 {
			return r.block(ctx, lease, rn.ID, map[string]string{"error": "run has no opening messages"})
		}

		if seq, pending := pendingCalls(msgs); len(pending) > 0 {
			for i, call := range pending {
				out, err := r.Gateway.Handle(ctx, gateway.Call{RunID: rn.ID, TaskID: task.ID, AssignmentID: task.AssignmentID, Seq: seq, Call: call, Lease: lease})
				if err != nil {
					return r.fail(ctx, lease, task, err)
				}
				switch out.Kind {
				case gateway.WaitApproval:
					return r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.WaitingApproval})
				case gateway.WaitEvent:
					rel := tasks.Release{Status: tasks.WaitingEvent}
					if out.Content != "" {
						rel.Result = map[string]string{"waiting": out.Content}
					}
					return r.Tasks.Release(ctx, lease, rel)
				case gateway.Paused:
					return r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Ready})
				case gateway.Blocked:
					if r.Outbox != nil {
						if _, err := r.Outbox.Notify(ctx, notify.Notification{AssignmentID: task.AssignmentID, TaskID: task.ID,
							DedupKey: "unknown-outcome:" + task.ID, Severity: assignments.SeverityAction,
							Title: "Did it happen? A task is waiting for you",
							Body: fmt.Sprintf("%q could not tell whether %s took effect, so it will not retry it. Check, then: agentd resolve <action-id> happened|not-happened",
								task.Title, call.Name),
						}); err != nil {
							return r.fail(ctx, lease, task, err)
						}
					}
					return r.block(ctx, lease, rn.ID, map[string]string{"error": "action outcome needs manual reconciliation", "detail": out.Content})
				case gateway.Unavailable:
					return r.waitForTool(ctx, lease, task, rn.ID, out)
				}
				reply := llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, Content: out.Content, Owner: ownersAnswer(r.Tools, call.Name, out.Content)}
				if err := r.appendMessage(ctx, rn.ID, len(msgs)+i, reply); err != nil {
					return r.fail(ctx, lease, task, err)
				}
			}
			continue
		}
		if n, err := r.deliverNotes(ctx, lease, rn.ID, len(msgs)); err != nil {
			return r.fail(ctx, lease, task, err)
		} else if n > 0 {
			continue
		}

		last := msgs[len(msgs)-1]
		if last.Role == llm.RoleAssistant {
			missing, err := r.missingEvidence(ctx, task)
			if err != nil {
				return r.fail(ctx, lease, task, err)
			}
			unseen, err := r.unseenEvents(ctx, task)
			if err != nil {
				return r.fail(ctx, lease, task, err)
			}
			if unseen > 0 {
				nudge := llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf(
					"%d new event(s) were linked to this task while you worked. Call task_events to read them before finishing.", unseen)}
				if err := r.appendMessage(ctx, rn.ID, len(msgs), nudge); err != nil {
					return r.fail(ctx, lease, task, err)
				}
				continue
			}
			if len(missing) == 0 {
				return r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Completed, Result: map[string]string{"summary": last.Content},
					FinishRun: rn.ID, RunStatus: "completed"})
			}
			if rejectedCompletions(msgs) >= r.MaxRejectedCompletions {
				return r.block(ctx, lease, rn.ID, map[string]string{
					"error": fmt.Sprintf("model claimed completion %d times without evidence of %v", r.MaxRejectedCompletions+1, missing)})
			}
			nudge := llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf(
				"%s no successful %v action is recorded for this task. Continue working.", rejectedCompletionPrefix, missing)}
			if err := r.appendMessage(ctx, rn.ID, len(msgs), nudge); err != nil {
				return r.fail(ctx, lease, task, err)
			}
			continue
		}

		if rn.Steps >= maxSteps {
			return r.block(ctx, lease, rn.ID, map[string]string{"error": fmt.Sprintf("step limit of %d reached", maxSteps)})
		}
		if s, err := system.Get(ctx, r.DB); err != nil || s.Halted {
			if err != nil {
				return r.fail(ctx, lease, task, err)
			}
			return r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Ready})
		}
		a, err := r.Assignments.Get(ctx, task.AssignmentID)
		if err != nil {
			return r.fail(ctx, lease, task, err)
		}
		fixed, err := r.keepsModel(ctx, task.ID, msgs)
		if err != nil {
			return r.fail(ctx, lease, task, err)
		}
		limited, err := r.limits(ctx, task.ID, a.Policy)
		if err != nil {
			return r.fail(ctx, lease, task, err)
		}
		if err := r.rechoose(ctx, lease, task.ID, &rn, limited, fixed); err != nil {
			return r.fail(ctx, lease, task, err)
		}
		provider, err := r.pinned(ctx, &rn, task.AssignmentID, limited, fixed)
		if err != nil {
			return r.block(ctx, lease, rn.ID, map[string]string{"error": err.Error()})
		}
		offered := func(name string) bool {
			return task.Allows(name) && a.Policy.Offers(name) && tools.Ready(r.Tools[name]) && tools.Permits(r.Tools[name], a.Builtin)
		}
		req := llm.Request{Tools: r.Tools.Definitions(offered)}
		// A run offered no tools answers in one call, so a summary would only add a second.
		if len(req.Tools) > 0 {
			wrote, stopped, err := r.compact(ctx, lease, task, &rn, provider, msgs)
			if stopped {
				return err
			}
			if wrote {
				continue
			}
		}
		req.Messages = View(msgs)
		res, ok, err := r.reserveCall(ctx, lease, task, rn.ID, provider, req)
		if !ok {
			return err
		}
		resp, streamed, err := r.complete(ctx, task, provider, req)
		if err != nil {
			if merr := r.markReservation(context.WithoutCancel(ctx), r.DB, res.id, "unknown"); merr != nil {
				err = errors.Join(err, merr)
			}
			if ctx.Err() == nil && !streamed {
				switched, ferr := r.fallback(ctx, &rn, task.AssignmentID, limited, msgs, fixed, err)
				if ferr != nil {
					return r.fail(ctx, lease, task, ferr)
				}
				if switched {
					continue
				}
			}
			if eerr := r.escalate(ctx, task.ID, a.Policy); eerr != nil {
				err = errors.Join(err, eerr)
			}
			return r.fail(ctx, lease, task, fmt.Errorf("model: %w", err))
		}
		if resp.StopReason == llm.StopRefusal || resp.StopReason == llm.StopMaxTokens {
			if err := r.recordUsage(ctx, r.DB, task, rn, res.id, resp); err != nil {
				return r.fail(ctx, lease, task, err)
			}
			if err := r.escalate(ctx, task.ID, a.Policy); err != nil {
				return r.fail(ctx, lease, task, err)
			}
			return r.fail(ctx, lease, task, fmt.Errorf("model stopped with %s", resp.StopReason))
		}
		resp.Message.Role = llm.RoleAssistant
		uniqueCallIDs(resp.Message.ToolCalls)
		quarantineInvalidArguments(resp.Message.ToolCalls)
		if err := r.appendModelMessage(ctx, lease, task, &rn, len(msgs), res.id, resp, nil); err != nil {
			if streamed {
				r.Deltas.Restarted(task.ID)
			}
			return r.fail(ctx, lease, task, err)
		}
	}
}

// reserveCall reserves budget for one model call. When ok is false no call may be made: the
// lease was released, with the assignment paused if its budget is spent, and err is what
// the attempt returns.
func (r *Runner) reserveCall(ctx context.Context, lease tasks.Lease, task tasks.Task, runID string, provider llm.Provider, req llm.Request) (res reservation, ok bool, err error) {
	res, err = r.reserve(ctx, task, runID, provider, req)
	if err != nil {
		return res, false, r.fail(ctx, lease, task, err)
	}
	if res.exhausted != "" {
		if err := r.Assignments.Pause(ctx, task.AssignmentID, assignments.PausedByBudget, res.exhausted, "budget"); err != nil && !errors.Is(err, assignments.ErrTerminated) {
			return res, false, r.fail(ctx, lease, task, err)
		}
		return res, false, r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Ready})
	}
	if res.wait {
		return res, false, r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Ready, NextRunAt: r.Now().Add(r.BaseBackoff)})
	}
	return res, true, nil
}

// uniqueCallIDs renames a call whose id repeats one earlier in the same reply to <id>_2,
// <id>_3 and so on, so each call gets its own action and its own result.
func uniqueCallIDs(calls []llm.ToolCall) {
	seen := map[string]bool{}
	for i, c := range calls {
		id := c.ID
		for n := 2; seen[id]; n++ {
			id = fmt.Sprintf("%s_%d", c.ID, n)
		}
		calls[i].ID = id
		seen[id] = true
	}
}

func quarantineInvalidArguments(calls []llm.ToolCall) {
	for i, c := range calls {
		if !json.Valid(c.Arguments) {
			calls[i].Arguments, _ = json.Marshal(string(c.Arguments))
		}
	}
}

func rejectedCompletions(msgs []llm.Message) int {
	n := 0
	for i := len(msgs) - 1; i >= 0 && msgs[i].Role != llm.RoleTool; i-- {
		if msgs[i].Role == llm.RoleUser && strings.HasPrefix(msgs[i].Content, retryPrefix) {
			break
		}
		if msgs[i].Role == llm.RoleUser && strings.HasPrefix(msgs[i].Content, rejectedCompletionPrefix) {
			n++
		}
	}
	return n
}

func pendingCalls(msgs []llm.Message) (int, []llm.ToolCall) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != llm.RoleAssistant {
			continue
		}
		answered := map[string]bool{}
		for _, m := range msgs[i+1:] {
			if m.Role == llm.RoleTool {
				answered[m.ToolCallID] = true
			}
		}
		var pending []llm.ToolCall
		for _, c := range msgs[i].ToolCalls {
			if !answered[c.ID] {
				pending = append(pending, c)
			}
		}
		return i, pending
	}
	return -1, nil
}

func (r *Runner) waitForTool(ctx context.Context, lease tasks.Lease, task tasks.Task, runID string, out gateway.Outcome) error {
	waited := r.Now().Sub(out.Since)
	if waited < r.ToolWait {
		delay := min(max(waited, r.BaseBackoff), maxToolBackoff)
		return r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Ready, NextRunAt: r.Now().Add(delay),
			Result: map[string]string{"waiting": out.Content}})
	}
	if r.Outbox != nil {
		if _, err := r.Outbox.Notify(ctx, notify.Notification{AssignmentID: task.AssignmentID, TaskID: task.ID,
			DedupKey: "tool-unavailable:" + task.ID, Severity: assignments.SeverityAction,
			Title: "Task blocked: " + out.Content,
			Body:  fmt.Sprintf("%q waited %s for the tool to come back. Reconnect it, then run: agentd retry %s", task.Title, r.ToolWait, task.ID),
		}); err != nil {
			return r.fail(ctx, lease, task, err)
		}
	}
	return r.block(ctx, lease, runID, map[string]string{"error": fmt.Sprintf("%s; waited %s", out.Content, r.ToolWait)})
}

func (r *Runner) block(ctx context.Context, lease tasks.Lease, runID string, cause map[string]string) error {
	return r.Tasks.Release(ctx, lease, tasks.Release{Status: tasks.Blocked, Result: cause, FinishRun: runID, RunStatus: "blocked"})
}

func (r *Runner) heartbeat(parent context.Context, lease tasks.Lease) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	every := r.HeartbeatEvery
	if every <= 0 {
		every = r.LeaseTTL / 3
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := r.Tasks.Renew(ctx, lease, r.LeaseTTL); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

func (r *Runner) fail(ctx context.Context, lease tasks.Lease, task tasks.Task, cause error) error {
	if errors.Is(cause, tasks.ErrLeaseLost) {
		return cause
	}
	if ctx.Err() != nil {
		if err := r.Tasks.Release(context.WithoutCancel(ctx), lease, tasks.Release{Status: tasks.Ready}); err != nil {
			return errors.Join(cause, err)
		}
		return cause
	}
	rel := tasks.Release{
		Status:       tasks.Retryable,
		NextRunAt:    r.Now().Add(r.BaseBackoff << task.AttemptCount),
		Result:       map[string]string{"error": cause.Error()},
		CountFailure: true,
	}
	if task.AttemptCount+1 >= task.MaxAttempts {
		rel.Status, rel.NextRunAt = tasks.Blocked, time.Time{}
	}
	if err := r.Tasks.Release(ctx, lease, rel); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// Serve runs housekeeping, the given number of workers, and one more worker that only
// takes interactive tasks so a person is never queued behind long background work.
func (r *Runner) Serve(ctx context.Context, owner string, workers int, poll time.Duration, log *slog.Logger) {
	done := make(chan struct{}, workers+2)
	go func() {
		defer func() { done <- struct{}{} }()
		for ctx.Err() == nil {
			if r.Housekeeping != nil {
				if err := r.housekeep(ctx); err != nil && ctx.Err() == nil {
					log.Error("housekeeping", "err", err)
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(poll):
			}
		}
	}()
	for i := range workers {
		id := fmt.Sprintf("%s-w%d", owner, i)
		go func() {
			defer func() { done <- struct{}{} }()
			for ctx.Err() == nil {
				worked, err := r.RunOnce(ctx, id)
				if err != nil && ctx.Err() == nil {
					log.Error("task attempt failed", "worker", id, "err", err)
				}
				if !worked {
					select {
					case <-ctx.Done():
					case <-time.After(poll):
					}
				}
			}
		}()
	}
	go func() {
		defer func() { done <- struct{}{} }()
		id := owner + "-interactive"
		for ctx.Err() == nil {
			worked, err := r.RunOnceInteractive(ctx, id)
			if err != nil && ctx.Err() == nil {
				log.Error("task attempt failed", "worker", id, "err", err)
			}
			if !worked {
				select {
				case <-ctx.Done():
				case <-r.wakeup():
				case <-time.After(min(poll, interactivePoll)):
				}
			}
		}
	}()
	for range workers + 2 {
		<-done
	}
}

func (r *Runner) housekeep(ctx context.Context) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return r.Housekeeping(ctx)
}

// complete calls the model. Only a task a person talks to directly is streamed, when its
// model can stream: an interactive task with no parent. Everything else waits for the
// whole reply, including an interactive task started by another task, whose reply is that
// task's to read. It reports whether any text was shown, because a model that has started
// answering is never silently replaced.
func (r *Runner) complete(ctx context.Context, task tasks.Task, provider llm.Provider, req llm.Request) (llm.Response, bool, error) {
	streamer, ok := provider.(llm.Streamer)
	if !ok || r.Deltas == nil || task.Priority < tasks.PriorityInteractive || task.ParentTaskID != "" {
		resp, err := provider.Complete(ctx, req)
		return resp, false, err
	}
	silence := r.StreamSilence
	if silence <= 0 {
		silence = 2 * time.Minute
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var quiet atomic.Bool
	timer := time.AfterFunc(silence, func() { quiet.Store(true); cancel() })
	defer timer.Stop()
	streamed := false
	defer func() {
		if p := recover(); p != nil {
			if streamed {
				r.Deltas.Restarted(task.ID)
			}
			panic(p)
		}
	}()
	resp, err := streamer.Stream(ctx, req, func(d llm.Delta) {
		timer.Reset(silence)
		if d.Text == "" {
			return
		}
		streamed = true
		r.Deltas.Delta(task.ID, d.Text)
	})
	if err != nil && quiet.Load() {
		err = fmt.Errorf("the model sent nothing for %s", silence)
	}
	if err != nil && streamed {
		r.Deltas.Restarted(task.ID)
	}
	return resp, streamed, err
}
