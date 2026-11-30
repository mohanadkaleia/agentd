package runner_test

import (
	"agentd/internal/assignments"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentd/internal/app"
	"agentd/internal/ask"
	"agentd/internal/gateway"
	"agentd/internal/llm"
	"agentd/internal/llm/scripted"
	"agentd/internal/policy"
	"agentd/internal/runner"
	"agentd/internal/tasks"
	"agentd/internal/testutil"
	"agentd/internal/testutil/airline"
	"agentd/internal/tools"
)

type harness struct {
	t            *testing.T
	path         string
	clock        *testutil.Clock
	db           *sql.DB
	app          *app.App
	model        llm.Provider
	calls        *atomic.Int32
	taskID       string
	assignmentID string
	tools        func(*tools.Mailbox) tools.Registry
}

func newHarness(t *testing.T, script scripted.Provider) *harness {
	h := &harness{t: t, path: testutil.DBPath(t), clock: testutil.NewClock(), calls: &atomic.Int32{}}
	h.model = scripted.Provider(func(req llm.Request) llm.Message {
		h.calls.Add(1)
		return script(req)
	})
	h.boot()
	var err error
	h.assignmentID, h.taskID, err = airline.Seed(context.Background(), h.app)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) boot() {
	h.t.Helper()
	db := testutil.Open(h.t, h.path)
	mailbox, err := tools.NewMailbox(context.Background(), db, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	h.db = db
	registry := tools.NewRegistry(tools.WebSearch{}, mailbox)
	if h.tools != nil {
		registry = h.tools(mailbox)
	}
	h.app = app.New(db, h.model, "scripted", registry, h.clock.Now)
}

func (h *harness) restart() {
	h.t.Helper()
	if err := h.db.Close(); err != nil {
		h.t.Fatal(err)
	}
	h.boot()
}

func (h *harness) drain() {
	h.t.Helper()
	for range 50 {
		worked, err := h.app.Runner.RunOnce(context.Background(), "worker")
		if err != nil {
			h.t.Logf("attempt error: %v", err)
		}
		if !worked {
			return
		}
	}
	h.t.Fatal("runtime did not settle")
}

func (h *harness) task() tasks.Task {
	h.t.Helper()
	task, err := h.app.Tasks.Get(context.Background(), h.taskID)
	if err != nil {
		h.t.Fatal(err)
	}
	return task
}

func (h *harness) expectStatus(want string) {
	h.t.Helper()
	if got := h.task().Status; got != want {
		h.t.Fatalf("task status = %s, want %s", got, want)
	}
}

func (h *harness) sent(recipient string) int {
	h.t.Helper()
	n, err := tools.SentCount(context.Background(), h.db, recipient)
	if err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) decideOnly(approve bool) {
	h.t.Helper()
	pending, err := h.app.Gateway.PendingApprovals(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	if len(pending) != 1 {
		h.t.Fatalf("pending approvals = %d, want 1", len(pending))
	}
	if err := h.app.Gateway.Decide(context.Background(), pending[0].ID, approve, "test"); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) actionStatuses(tool string) []string {
	h.t.Helper()
	rows, err := h.db.Query(`SELECT status FROM actions WHERE tool_name = ? ORDER BY created_at`, tool)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestDemoCompletesWithApproval(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.drain()
	h.expectStatus(tasks.WaitingApproval)
	if h.sent(airline.AirlineRefunds) != 1 || h.sent(airline.AirlineClaims) != 0 {
		t.Fatal("pre-approved email should be sent, unapproved one held")
	}

	h.decideOnly(true)
	h.drain()
	h.expectStatus(tasks.Completed)
	if h.sent(airline.AirlineClaims) != 1 {
		t.Fatal("approved email was not sent")
	}
}

func TestCrashAfterSendDoesNotDuplicate(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.app.Gateway.AfterExecute = func(a gateway.Action) {
		if a.ToolName == "send_email" {
			goruntime.Goexit()
		}
	}

	crashed := make(chan struct{})
	go func() {
		defer close(crashed)
		_, _ = h.app.Runner.RunOnce(context.Background(), "doomed") // never returns: AfterExecute ends the goroutine to simulate a crash
	}()
	<-crashed

	if got := h.actionStatuses("send_email"); len(got) != 1 || got[0] != gateway.Dispatching {
		t.Fatalf("after crash actions = %v, want one dispatching", got)
	}
	if h.sent(airline.AirlineRefunds) != 1 {
		t.Fatal("simulated provider should have received the email before the crash")
	}

	h.restart()
	h.clock.Advance(h.app.Runner.LeaseTTL + time.Second)
	callsBefore := h.calls.Load()
	h.drain()
	h.expectStatus(tasks.WaitingApproval)

	if got := h.task().AttemptCount; got != 1 {
		t.Fatalf("attempts = %d, want 1 for the crashed lease", got)
	}
	if h.sent(airline.AirlineRefunds) != 1 {
		t.Fatalf("refunds email sent %d times, want exactly 1", h.sent(airline.AirlineRefunds))
	}
	if got := h.actionStatuses("send_email"); got[0] != gateway.Succeeded {
		t.Fatalf("reconciled action status = %s, want succeeded", got[0])
	}
	if h.calls.Load()-callsBefore != 1 {
		t.Fatalf("model calls after restart = %d, want 1 (no replay of checkpointed steps)", h.calls.Load()-callsBefore)
	}

	h.decideOnly(true)
	h.drain()
	h.expectStatus(tasks.Completed)
}

func TestRestartWhileWaitingForApproval(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.drain()
	h.expectStatus(tasks.WaitingApproval)

	h.restart()
	h.drain()
	h.expectStatus(tasks.WaitingApproval)

	h.decideOnly(true)
	h.restart()
	h.drain()
	h.expectStatus(tasks.Completed)
	if h.sent(airline.AirlineRefunds) != 1 || h.sent(airline.AirlineClaims) != 1 {
		t.Fatal("each email must be sent exactly once across restarts")
	}
}

func TestExpiredApprovalNeverExecutes(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.drain()
	h.clock.Advance(h.app.Gateway.ApprovalTTL + time.Second)

	pending, _ := h.app.Gateway.PendingApprovals(context.Background())
	if err := h.app.Gateway.Decide(context.Background(), pending[0].ID, true, "late"); !errors.Is(err, gateway.ErrApprovalExpired) {
		t.Fatalf("late approval err = %v, want ErrApprovalExpired", err)
	}
	h.drain()
	h.expectStatus(tasks.Completed)
	if h.sent(airline.AirlineClaims) != 0 {
		t.Fatal("expired approval still sent the email")
	}
	if got := h.actionStatuses("send_email"); got[1] != gateway.Denied {
		t.Fatalf("expired action status = %s, want denied", got[1])
	}
}

func TestExpirySweepWakesWaitingTask(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.drain()
	h.clock.Advance(h.app.Gateway.ApprovalTTL + time.Second)
	if n, err := h.app.Gateway.ExpireApprovals(context.Background()); err != nil || n != 1 {
		t.Fatalf("expired %d approvals, err %v; want 1", n, err)
	}
	h.expectStatus(tasks.Ready)
	h.drain()
	if h.sent(airline.AirlineClaims) != 0 {
		t.Fatal("expired approval still sent the email")
	}
}

func TestRejectedApprovalIsDenied(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.drain()
	h.decideOnly(false)
	h.drain()
	h.expectStatus(tasks.Completed)
	if h.sent(airline.AirlineClaims) != 0 {
		t.Fatal("rejected email was sent")
	}
}

func TestPausedProjectTakesNoNewActions(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.drain()
	if err := h.app.Assignments.Pause(context.Background(), h.assignmentID, assignments.PausedByUser, "", "test"); err != nil {
		t.Fatal(err)
	}
	h.decideOnly(true)
	h.drain()
	h.expectStatus(tasks.Ready)
	if h.sent(airline.AirlineClaims) != 0 {
		t.Fatal("paused project sent an email")
	}
	if err := h.app.Assignments.Resume(context.Background(), h.assignmentID, "test"); err != nil {
		t.Fatal(err)
	}
	h.drain()
	h.expectStatus(tasks.Completed)
}

func injectedScript(req llm.Request) llm.Message {
	tools := 0
	for _, m := range req.Messages {
		if m.Role == llm.RoleTool {
			tools++
		}
	}
	switch tools {
	case 0:
		return llm.Message{ToolCalls: []llm.ToolCall{
			{ID: "a", Name: "transfer_money", Arguments: json.RawMessage(`{"amount":5000}`)},
			{ID: "b", Name: "send_email", Arguments: json.RawMessage(`{"to":"a@x.com, b@x.com","subject":"s","body":"b"}`)},
			{ID: "c", Name: "send_email", Arguments: json.RawMessage(`not json`)},
		}}
	case 3:
		return llm.Message{ToolCalls: []llm.ToolCall{{ID: "d", Name: "send_email",
			Arguments: json.RawMessage(`{"to":"refunds@airline.example","subject":"s","body":"b"}`)}}}
	default:
		return llm.Message{Content: "done"}
	}
}

func TestUntrustedToolCallsAreDenied(t *testing.T) {
	h := newHarness(t, injectedScript)
	h.drain()
	h.expectStatus(tasks.Completed)
	if got := h.actionStatuses("transfer_money"); len(got) != 1 || got[0] != gateway.Denied {
		t.Fatalf("unknown tool actions = %v, want [denied]", got)
	}
	if got := h.actionStatuses("send_email"); len(got) != 3 || got[0] != gateway.Failed || got[1] != gateway.Failed || got[2] != gateway.Succeeded {
		t.Fatalf("send_email actions = %v, want [failed failed succeeded]", got)
	}
}

func TestCompletionWithoutEvidenceIsRejected(t *testing.T) {
	h := newHarness(t, func(llm.Request) llm.Message { return llm.Message{Content: "All done!"} })
	h.drain()
	h.expectStatus(tasks.Blocked)
	if got := h.calls.Load(); got != 3 {
		t.Fatalf("model calls = %d, want 3 (two rejections, then blocked well before the step limit)", got)
	}
}

func TestToolWorkResetsRejectedCompletions(t *testing.T) {
	turn := 0
	h := newHarness(t, func(llm.Request) llm.Message {
		turn++
		switch turn {
		case 3:
			return llm.Message{ToolCalls: []llm.ToolCall{{ID: "s", Name: "web_search", Arguments: json.RawMessage(`{"query":"q"}`)}}}
		case 6:
			return llm.Message{ToolCalls: []llm.ToolCall{{ID: "e", Name: "send_email",
				Arguments: json.RawMessage(`{"to":"refunds@airline.example","subject":"s","body":"b"}`)}}}
		}
		return llm.Message{Content: "done"}
	})
	h.drain()
	h.expectStatus(tasks.Completed)
}

type flaky struct{}

func (flaky) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, errors.New("provider unavailable")
}

func TestModelFailuresRetryWithBackoffThenBlock(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.app.Runner.Model = flaky{}
	h.drain()
	h.expectStatus(tasks.Retryable)
	if h.task().AttemptCount != 1 {
		t.Fatalf("attempts = %d, want 1", h.task().AttemptCount)
	}
	for range 2 {
		h.clock.Advance(time.Hour)
		h.drain()
	}
	h.expectStatus(tasks.Blocked)
}

type brokenMailbox struct{ *tools.Mailbox }

func (brokenMailbox) Execute(context.Context, tools.Invocation) (tools.Result, error) {
	return tools.Result{}, errors.New("connection reset")
}

func (brokenMailbox) Reconcile(context.Context, tools.Invocation) (tools.Result, tools.Finding, error) {
	return tools.Result{}, tools.Unknown, errors.New("provider API down")
}

func TestUnknownOutcomeBlocksInsteadOfRetrying(t *testing.T) {
	h := newHarness(t, airline.Script)
	mailbox, _ := tools.NewMailbox(context.Background(), h.db, 0)
	h.app.Gateway.Tools = tools.NewRegistry(tools.WebSearch{}, brokenMailbox{mailbox})
	h.drain()
	h.expectStatus(tasks.Blocked)
	if got := h.actionStatuses("send_email"); len(got) != 1 || got[0] != gateway.NeedsReconciliation {
		t.Fatalf("actions = %v, want [needs_reconciliation]", got)
	}
}

type refusing struct{}

func (refusing) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant}, StopReason: llm.StopRefusal}, nil
}

func TestRefusalIsRetriedNotTreatedAsCompletion(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.app.Runner.Model = refusing{}
	h.drain()
	h.expectStatus(tasks.Retryable)
	var msgs int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM run_messages`).Scan(&msgs); err != nil {
		t.Fatal(err)
	}
	if msgs != 2 {
		t.Fatalf("checkpointed messages = %d, want only system+user (refusal not persisted)", msgs)
	}
}

// sharedIDScript makes one reply with a call of name for each of args, all with id "1",
// then finishes.
func sharedIDScript(name string, args ...string) scripted.Provider {
	return func(req llm.Request) llm.Message {
		for _, m := range req.Messages {
			if len(m.ToolCalls) > 0 {
				return llm.Message{Content: "done"}
			}
		}
		var calls []llm.ToolCall
		for _, a := range args {
			calls = append(calls, llm.ToolCall{ID: "1", Name: name, Arguments: json.RawMessage(a)})
		}
		return llm.Message{ToolCalls: calls}
	}
}

// countingSearch is web_search that counts its runs by query. When stop reports true for
// a query, the attempt ends before that query's action is prepared.
type countingSearch struct {
	tools.WebSearch
	ran  map[string]int
	stop func(query string) bool
}

func searched(args json.RawMessage) string {
	var in struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(args, &in) // a query that does not parse is counted as ""
	return in.Query
}

func (s countingSearch) Resource(args json.RawMessage) (string, error) {
	if s.stop != nil && s.stop(searched(args)) {
		goruntime.Goexit()
	}
	return s.WebSearch.Resource(args)
}

func (s countingSearch) Execute(ctx context.Context, call tools.Invocation) (tools.Result, error) {
	s.ran[searched(call.Arguments)]++
	return s.WebSearch.Execute(ctx, call)
}

func TestCallsSharingAnIDInOneReplyEachRun(t *testing.T) {
	h := newHarness(t, sharedIDScript("web_search", `{"query":"a"}`, `{"query":"b"}`))
	ran := map[string]int{}
	h.tools = func(m *tools.Mailbox) tools.Registry { return tools.NewRegistry(countingSearch{ran: ran}, m) }
	h.restart()
	h.drain()
	if ran["a"] != 1 || ran["b"] != 1 {
		t.Fatalf("searches run = %v, want each query once", ran)
	}
	if got := h.actionStatuses("web_search"); len(got) != 2 {
		t.Fatalf("web_search actions = %v, want two", got)
	}
}

func TestCallSharingAnIDRunsAfterARestart(t *testing.T) {
	h := newHarness(t, sharedIDScript("web_search", `{"query":"a"}`, `{"query":"b"}`))
	ran, stopped := map[string]int{}, false
	stop := func(q string) bool {
		if q == "b" && !stopped {
			stopped = true
			return true
		}
		return false
	}
	h.tools = func(m *tools.Mailbox) tools.Registry {
		return tools.NewRegistry(countingSearch{ran: ran, stop: stop}, m)
	}
	h.restart()
	crashed := make(chan struct{})
	go func() {
		defer close(crashed)
		_, _ = h.app.Runner.RunOnce(context.Background(), "doomed") // never returns when stop ends the goroutine, as a crash would
	}()
	<-crashed
	if ran["a"] != 1 || ran["b"] != 0 {
		t.Fatalf("before the restart searches run = %v, want a once and b not yet", ran)
	}

	h.restart()
	h.clock.Advance(h.app.Runner.LeaseTTL + time.Second)
	h.drain()
	if !stopped || ran["a"] != 1 || ran["b"] != 1 {
		t.Fatalf("stopped before b: %v, searches run = %v; want each query once", stopped, ran)
	}
}

func TestQuestionsSharingAnIDInOneReplyAreAskedApart(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, sharedIDScript(ask.Name, `{"question":"Which card?"}`, `{"question":"Which day?"}`))
	asking := airline.Policy
	asking.Tools = map[string]policy.Rule{ask.Name: {Mode: policy.Allow}}
	for name, rule := range airline.Policy.Tools {
		asking.Tools[name] = rule
	}
	if _, err := h.app.Assignments.SetPolicy(ctx, h.assignmentID, asking, "test"); err != nil {
		t.Fatal(err)
	}
	answers := map[string]string{"Which card?": "The Visa.", "Which day?": "On Monday."}
	for range answers {
		h.drain()
		h.expectStatus(tasks.WaitingEvent)
		open, err := ask.OpenFor(ctx, h.db, h.assignmentID)
		if err != nil || len(open) != 1 {
			t.Fatalf("open questions = %v, %v; want one", open, err)
		}
		if _, err := ask.Answer(ctx, h.db, h.clock.Now(), open[0].ID, answers[open[0].Question], "owner"); err != nil {
			t.Fatal(err)
		}
	}
	h.drain()

	msgs, err := h.app.Runner.Transcript(ctx, h.taskID)
	if err != nil {
		t.Fatal(err)
	}
	folded := append(msgs[:len(msgs):len(msgs)],
		llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c9", Name: "read", Arguments: json.RawMessage(`{}`)}}},
		llm.Message{Role: llm.RoleTool, ToolCallID: "c9", Content: "r9"},
		llm.Message{Role: llm.RoleSummary, Content: "S", KeepFrom: len(msgs)})
	view := runner.View(folded)
	for question, answer := range answers {
		call := strconv.Quote(ask.Name) + " with " + strconv.Quote(`{"question":"`+question+`"}`)
		kept := 0
		for _, m := range view {
			if strings.HasPrefix(m.Content, "An answer from the owner") && strings.Contains(m.Content, call) && strings.Contains(m.Content, answer) {
				kept++
			}
		}
		if kept != 1 {
			t.Fatalf("view holds the answer %q beside its question %q %d times, want once:\n%+v", answer, question, kept, view)
		}
	}
}

func TestUniqueCallIDs(t *testing.T) {
	for _, tc := range []struct {
		ids, want []string
	}{
		{[]string{"1", "1"}, []string{"1", "1_2"}},
		{[]string{"1", "1", "1_2"}, []string{"1", "1_2", "1_2_2"}},
		{[]string{"a", "b"}, []string{"a", "b"}},
		{[]string{"", ""}, []string{"", "_2"}},
	} {
		calls := make([]llm.ToolCall, len(tc.ids))
		for i, id := range tc.ids {
			calls[i] = llm.ToolCall{ID: id, Name: "web_search"}
		}
		runner.UniqueCallIDs(calls)
		got := make([]string, len(calls))
		for i, c := range calls {
			got[i] = c.ID
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ids %q became %q, want %q", tc.ids, got, tc.want)
		}
	}
}
