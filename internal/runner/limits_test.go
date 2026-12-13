package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentd/internal/gateway"
	"agentd/internal/llm"
	"agentd/internal/llm/scripted"
	"agentd/internal/policy"
	"agentd/internal/tasks"
	"agentd/internal/testutil/airline"
)

type priced struct {
	inner llm.Provider
	cost  int64
}

func (p priced) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	resp, err := p.inner.Complete(ctx, req)
	resp.Model = "test-model"
	resp.Usage = llm.Usage{InputTokens: 100, OutputTokens: 10, CostMicros: p.cost}
	return resp, err
}

func (h *harness) count(query string, args ...any) int64 {
	h.t.Helper()
	var n int64
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestBudgetPausesProjectAndResumesSameRun(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.app.Runner.Model = priced{inner: h.model, cost: 1_500_000}
	ctx := context.Background()

	h.drain()
	p, _ := h.app.Assignments.Get(ctx, h.assignmentID)
	if p.Status != "paused" || !strings.Contains(p.StatusReason, "LLM budget exhausted") {
		t.Fatalf("project = %s (%q), want paused for budget", p.Status, p.StatusReason)
	}
	h.expectStatus(tasks.Ready)
	if got := h.count(`SELECT SUM(cost_micros) FROM model_usage WHERE assignment_id = ?`, h.assignmentID); got != 3_000_000 {
		t.Fatalf("recorded spend = %d micros, want 3000000", got)
	}

	raised := airline.Policy
	raised.Limits.MaxLLMSpendUSD = 10
	if _, err := h.app.Assignments.SetPolicy(ctx, h.assignmentID, raised, "test"); err != nil {
		t.Fatal(err)
	}
	if err := h.app.Assignments.Resume(ctx, h.assignmentID, "test"); err != nil {
		t.Fatal(err)
	}
	h.drain()
	h.decideOnly(true)
	h.drain()

	h.expectStatus(tasks.Completed)
	if got := h.count(`SELECT COUNT(*) FROM runs`); got != 1 {
		t.Fatalf("runs = %d, want 1 (pausing must not restart the run)", got)
	}
	if h.sent(airline.AirlineRefunds) != 1 {
		t.Fatal("refunds email was resent after the budget pause")
	}
	if got := h.count(`SELECT policy_version FROM assignments WHERE id = ?`, h.assignmentID); got != 2 {
		t.Fatalf("policy_version = %d, want 2", got)
	}
}

func emailScript(n int) func(llm.Request) llm.Message {
	return func(req llm.Request) llm.Message {
		done := 0
		for _, m := range req.Messages {
			if m.Role == llm.RoleTool {
				done++
			}
		}
		if done < n {
			body, _ := json.Marshal(map[string]string{"to": airline.AirlineRefunds, "subject": fmt.Sprint("note ", done), "body": "b"})
			return llm.Message{ToolCalls: []llm.ToolCall{{ID: fmt.Sprint("e", done), Name: "send_email", Arguments: body}}}
		}
		return llm.Message{Content: "sent what I could"}
	}
}

func TestToolRateLimitDeniesThenRecovers(t *testing.T) {
	h := newHarness(t, emailScript(3))
	ctx := context.Background()
	limited := airline.Policy
	limited.Limits.ToolRates = map[string]policy.RateLimit{"send_email": {Max: 2, Per: policy.Duration{Duration: 24 * time.Hour}}}
	if _, err := h.app.Assignments.SetPolicy(ctx, h.assignmentID, limited, "test"); err != nil {
		t.Fatal(err)
	}

	h.drain()
	h.expectStatus(tasks.Completed)
	if h.sent(airline.AirlineRefunds) != 2 {
		t.Fatalf("emails sent = %d, want 2", h.sent(airline.AirlineRefunds))
	}
	statuses := h.actionStatuses("send_email")
	if len(statuses) != 3 || statuses[2] != gateway.Denied {
		t.Fatalf("send_email actions = %v, want the third denied", statuses)
	}
	var reason string
	if err := h.db.QueryRow(`SELECT result_json FROM actions WHERE status = 'denied'`).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reason, "rate limit reached: 2 send_email per 24h") {
		t.Fatalf("denial reason = %s", reason)
	}

	h.clock.Advance(25 * time.Hour)
	next, err := h.app.Tasks.Create(ctx, tasks.NewTask{AssignmentID: h.assignmentID, Title: "again", Objective: "send again"})
	if err != nil {
		t.Fatal(err)
	}
	h.app.Runner.Model = scripted.Provider(emailScript(1))
	h.drain()
	if task, _ := h.app.Tasks.Get(ctx, next); task.Status != tasks.Completed {
		t.Fatalf("next task = %s", task.Status)
	}
	if h.sent(airline.AirlineRefunds) != 3 {
		t.Fatal("sending did not resume after the window passed")
	}
}

func TestRefusedResponsesStillCountTowardBudget(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.app.Runner.Model = priced{inner: refusing{}, cost: 700}
	h.drain()
	if got := h.count(`SELECT SUM(cost_micros) FROM model_usage`); got != 700 {
		t.Fatalf("spend after a refusal = %d, want 700", got)
	}
}

func TestPeriodicBudgetPausesThenAutoResumes(t *testing.T) {
	h := newHarness(t, airline.Script)
	ctx := context.Background()
	periodic := airline.Policy
	periodic.Limits.MaxLLMSpendUSD = 3
	periodic.Limits.BudgetPeriod = policy.Duration{Duration: 7 * 24 * time.Hour}
	if _, err := h.app.Assignments.SetPolicy(ctx, h.assignmentID, periodic, "test"); err != nil {
		t.Fatal(err)
	}
	h.app.Runner.Model = priced{inner: h.model, cost: 1_500_000}
	h.drain()
	if a, _ := h.app.Assignments.Get(ctx, h.assignmentID); a.PausedBy != "budget" {
		t.Fatalf("paused_by = %q, want budget", a.PausedBy)
	}

	h.clock.Advance(6 * 24 * time.Hour)
	if err := h.app.Runner.ResumeWithinBudget(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _ := h.app.Assignments.Get(ctx, h.assignmentID); a.Status != "paused" {
		t.Fatal("resumed before the spend left the budget window")
	}

	h.clock.Advance(2 * 24 * time.Hour)
	if err := h.app.Runner.ResumeWithinBudget(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _ := h.app.Assignments.Get(ctx, h.assignmentID); a.Status != "active" {
		t.Fatalf("status after the window rolled = %s, want active", a.Status)
	}

	if err := h.app.Assignments.Pause(ctx, h.assignmentID, "user", "", "test"); err != nil {
		t.Fatal(err)
	}
	if err := h.app.Runner.ResumeWithinBudget(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _ := h.app.Assignments.Get(ctx, h.assignmentID); a.Status != "paused" {
		t.Fatal("budget housekeeping resumed an assignment the user paused")
	}
}

// estimated is a model with a fixed cost estimate. Its n-th call fails with errs[n-1], if
// there is one, and succeeds after that.
type estimated struct {
	estimate int64
	cost     int64
	entered  chan struct{}
	release  chan struct{}
	errs     []error
	calls    atomic.Int32
}

func (e *estimated) MaxCostMicros(llm.Request) int64 { return e.estimate }

func (e *estimated) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	n := int(e.calls.Add(1))
	if n == 1 && e.entered != nil {
		e.entered <- struct{}{}
		<-e.release
	}
	if n <= len(e.errs) {
		return llm.Response{}, e.errs[n-1]
	}
	return llm.Response{Model: "test-model", Message: llm.Message{Content: "done"},
		Usage: llm.Usage{CostMicros: e.cost}}, nil
}

func budgeted(t *testing.T, h *harness, usd float64) {
	t.Helper()
	p := airline.Policy
	p.Limits.MaxLLMSpendUSD = usd
	if _, err := h.app.Assignments.SetPolicy(context.Background(), h.assignmentID, p, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentWorkersCannotOvercommitBudget(t *testing.T) {
	h := newHarness(t, airline.Script)
	ctx := context.Background()
	budgeted(t, h, 1)
	provider := &estimated{estimate: 600_000, cost: 300_000, entered: make(chan struct{}), release: make(chan struct{})}
	h.app.Runner.Model = provider
	if _, err := h.app.Tasks.Create(ctx, tasks.NewTask{AssignmentID: h.assignmentID, Title: "second", Objective: "o"}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := h.app.Runner.RunOnce(ctx, "w1"); err != nil {
			t.Error(err)
		}
	}()
	<-provider.entered

	if _, err := h.app.Runner.RunOnce(ctx, "w2"); err != nil {
		t.Fatal(err)
	}
	if got := provider.calls.Load(); got != 1 {
		t.Fatalf("model calls = %d while one call held $0.60 of a $1 budget; want the second worker to wait", got)
	}
	if got := h.count(`SELECT COUNT(*) FROM tasks WHERE status = 'ready' AND next_run_at > ?`, h.clock.Now().UnixMilli()); got != 1 {
		t.Fatalf("deferred ready tasks = %d, want the second worker's task deferred", got)
	}

	close(provider.release)
	<-done
	h.clock.Advance(time.Minute)
	h.drain()
	if got := provider.calls.Load(); got < 2 {
		t.Fatalf("model calls = %d, want the waiting worker to run once the first call settled at $0.30", got)
	}
	if got := h.count(`SELECT COALESCE(SUM(cost_micros), 0) FROM model_usage`); got > 1_000_000+provider.estimate {
		t.Fatalf("spend = %d micros, more than one call past the $1 budget", got)
	}
	if got := h.count(`SELECT COUNT(*) FROM model_reservations WHERE status != 'settled'`); got != 0 {
		t.Fatalf("open reservations = %d, want all settled", got)
	}
}

func TestFailedModelCallKeepsItsReservation(t *testing.T) {
	h := newHarness(t, airline.Script)
	ctx := context.Background()
	budgeted(t, h, 1)
	h.app.Runner.Model = &estimated{estimate: 400_000, errs: []error{errAmbiguous}}
	if _, err := h.app.Runner.RunOnce(ctx, "w"); err == nil {
		t.Fatal("want the model error")
	}
	if got := h.count(`SELECT COUNT(*) FROM model_reservations WHERE status = 'unknown' AND estimate_micros = 400000`); got != 1 {
		t.Fatalf("unknown reservations = %d, want the failed call's estimate kept", got)
	}
	a, _ := h.app.Assignments.Get(ctx, h.assignmentID)
	if b, _ := h.app.Runner.Budget(ctx, a); b.ReservedMicros != 400_000 {
		t.Fatalf("reserved = %d, want 400000 still counted", b.ReservedMicros)
	}
}

var errAmbiguous = errors.New("connection reset after the request was sent")

func repeat(err error, n int) []error {
	errs := make([]error, n)
	for i := range errs {
		errs[i] = err
	}
	return errs
}

// failOnce creates a task and runs one attempt, which must make one model call.
func failOnce(t *testing.T, h *harness, provider *estimated) {
	t.Helper()
	ctx := context.Background()
	h.clock.Advance(time.Hour)
	if _, err := h.app.Tasks.Create(ctx, tasks.NewTask{AssignmentID: h.assignmentID, Title: "message", Objective: "o"}); err != nil {
		t.Fatal(err)
	}
	before := provider.calls.Load()
	if _, err := h.app.Runner.RunOnce(ctx, "w"); err == nil {
		t.Fatal("want the model error")
	}
	if got := provider.calls.Load(); got != before+1 {
		t.Fatalf("model calls = %d, want %d", got, before+1)
	}
}

func TestFreeFailuresReleaseReservation(t *testing.T) {
	h := newHarness(t, airline.Script)
	ctx := context.Background()
	budgeted(t, h, 5)
	free := llm.NotBilled(errors.New("401 invalid x-api-key"))
	provider := &estimated{estimate: 350_000, cost: 1000, errs: repeat(free, 14)}
	h.app.Runner.Model = provider
	for range 14 {
		failOnce(t, h, provider)
	}
	if got := h.count(`SELECT COUNT(*) FROM model_reservations WHERE status != 'settled'`); got != 0 {
		t.Fatalf("open or unknown reservations = %d after calls that cost nothing, want 0", got)
	}
	a, _ := h.app.Assignments.Get(ctx, h.assignmentID)
	if b, _ := h.app.Runner.Budget(ctx, a); b.ReservedMicros != 0 || b.SpentMicros != 0 {
		t.Fatalf("budget = %+v, want nothing held or spent", b)
	}

	h.clock.Advance(time.Hour)
	next, err := h.app.Tasks.Create(ctx, tasks.NewTask{AssignmentID: h.assignmentID, Title: "next", Objective: "o", Priority: tasks.PriorityInteractive})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.Runner.RunOnce(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	if task, _ := h.app.Tasks.Get(ctx, next); task.Status != tasks.Completed {
		t.Fatalf("next task = %s, want it to make its call and finish", task.Status)
	}
	if got := provider.calls.Load(); got != 15 {
		t.Fatalf("model calls = %d, want 15", got)
	}
}

func TestUnknownHoldDoesNotWaitForever(t *testing.T) {
	h := newHarness(t, airline.Script)
	ctx := context.Background()
	budgeted(t, h, 1)
	provider := &estimated{estimate: 400_000, cost: 300_000, errs: repeat(errAmbiguous, 2)}
	h.app.Runner.Model = provider
	failOnce(t, h, provider)
	failOnce(t, h, provider)
	if got := h.count(`SELECT COUNT(*) FROM model_reservations WHERE status = 'unknown'`); got != 2 {
		t.Fatalf("unknown reservations = %d, want 2", got)
	}

	// $0.80 is held and nothing is in flight, so one call may start although it may not fit.
	h.clock.Advance(time.Hour)
	if _, err := h.app.Runner.RunOnce(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	if got := provider.calls.Load(); got != 3 {
		t.Fatalf("model calls = %d, want the third call made instead of waiting on unknown holds", got)
	}

	// Spend plus holds now reach the limit: the assignment pauses and says why.
	h.clock.Advance(time.Hour)
	for range 5 {
		if _, err := h.app.Runner.RunOnce(ctx, "w"); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := h.app.Assignments.Get(ctx, h.assignmentID)
	if a.PausedBy != "budget" || !strings.Contains(a.StatusReason, "held for calls whose cost is not yet known") {
		t.Fatalf("assignment = %s by %q (%q), want paused by budget naming the held amount", a.Status, a.PausedBy, a.StatusReason)
	}
	if got := provider.calls.Load(); got != 3 {
		t.Fatalf("model calls = %d after the budget ran out, want 3", got)
	}
	if got := h.count(`SELECT COUNT(*) FROM tasks WHERE status = 'ready' AND next_run_at > ?`, h.clock.Now().UnixMilli()); got != 0 {
		t.Fatalf("tasks deferred to wait for budget = %d, want none", got)
	}
}

func TestOrphanedReservationDoesNotBlock(t *testing.T) {
	h := newHarness(t, airline.Script)
	ctx := context.Background()
	budgeted(t, h, 1)
	h.clock.Advance(time.Second) // the seed task stays first in line
	orphan, err := h.app.Tasks.Create(ctx, tasks.NewTask{AssignmentID: h.assignmentID, Title: "crashed", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	now := h.clock.Now().UnixMilli()
	for _, q := range []string{
		`UPDATE tasks SET status = 'running', lease_owner = 'gone', lease_until = ? WHERE id = ?`,
		`INSERT INTO runs (id, task_id, model_id, status, started_at) VALUES ('run_orphan', ?2, 'test-model', 'running', ?1)`,
		`INSERT INTO model_reservations (assignment_id, task_id, run_id, estimate_micros, status, created_at)
			VALUES ((SELECT assignment_id FROM tasks WHERE id = ?2), ?2, 'run_orphan', 600000, 'reserved', ?1)`,
	} {
		if _, err := h.db.Exec(q, now-1, orphan); err != nil {
			t.Fatal(err)
		}
	}
	provider := &estimated{estimate: 600_000, cost: 1000}
	h.app.Runner.Model = provider
	if _, err := h.app.Runner.RunOnce(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	if got := provider.calls.Load(); got == 0 {
		t.Fatal("no model call: the task waited on a reservation whose task is no longer running")
	}
	if got := h.count(`SELECT COUNT(*) FROM runs WHERE task_id = ?`, h.taskID); got != 1 {
		t.Fatalf("runs of the seed task = %d, want the seed task to have run", got)
	}
}
