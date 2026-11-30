package notify_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agentd/internal/assignments"
	"agentd/internal/notify"
	"agentd/internal/policy"
	"agentd/internal/testutil"
	"agentd/internal/tools"
)

func setup(t *testing.T) (*notify.Outbox, *testutil.Clock, string) {
	clock := testutil.NewClock()
	db := testutil.Open(t, testutil.DBPath(t))
	store := &assignments.Store{DB: db, Now: clock.Now}
	id, err := store.CreateResponsibility(context.Background(), assignments.NewResponsibility{
		Name: "watch", Objective: "o",
		Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1, BudgetPeriod: policy.Duration{Duration: 720 * time.Hour}}},
		Notifications: assignments.NotificationPolicy{
			MinSeverity: assignments.SeverityAttention,
			DedupWindow: policy.Duration{Duration: 24 * time.Hour},
			MaxPerDay:   2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &notify.Outbox{DB: db, Assignments: store, Now: clock.Now}, clock, id
}

func send(t *testing.T, o *notify.Outbox, id, key string, sev assignments.Severity) notify.Result {
	t.Helper()
	r, err := o.Notify(context.Background(), notify.Notification{AssignmentID: id, DedupKey: key, Severity: sev, Title: key, Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDuplicateAlertsAreCollapsedWithinTheWindow(t *testing.T) {
	o, clock, id := setup(t)
	first := send(t, o, id, "thing-x:2026-11-20", assignments.SeverityAction)
	again := send(t, o, id, "thing-x:2026-11-20", assignments.SeverityAction)
	if first.Status != notify.Pending || !again.Duplicate || again.ID != first.ID {
		t.Fatalf("first=%+v again=%+v, want the repeat collapsed into the first", first, again)
	}
	clock.Advance(25 * time.Hour)
	later := send(t, o, id, "thing-x:2026-11-20", assignments.SeverityAction)
	if later.Duplicate || later.ID == first.ID {
		t.Fatalf("after the window = %+v, want a fresh notification", later)
	}
}

func TestSeverityFloorAndDailyCap(t *testing.T) {
	o, _, id := setup(t)
	if r := send(t, o, id, "minor", assignments.SeverityInfo); r.Status != notify.Suppressed {
		t.Fatalf("info below the attention floor = %+v", r)
	}
	send(t, o, id, "a", assignments.SeverityAttention)
	send(t, o, id, "b", assignments.SeverityAttention)
	third := send(t, o, id, "c", assignments.SeverityAction)
	if third.Status != notify.Suppressed || third.Reason == "" {
		t.Fatalf("third alert in a day = %+v, want suppressed by the daily cap", third)
	}
}

func TestToolReconcilesInsteadOfResending(t *testing.T) {
	o, _, id := setup(t)
	tool := &notify.Tool{Outbox: o}
	args, _ := json.Marshal(map[string]string{"severity": "action", "title": "t", "body": "b", "dedup_key": "k"})
	call := tools.Invocation{AssignmentID: id, ActionID: "act_1", Arguments: args, IdempotencyKey: "run:1:c"}
	if _, finding, _ := tool.Reconcile(context.Background(), call); finding != tools.NotHappened {
		t.Fatal("found a notification that was never sent")
	}
	if _, err := tool.Execute(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	if _, finding, _ := tool.Reconcile(context.Background(), call); finding != tools.Happened {
		t.Fatal("reconcile missed the sent notification")
	}
	var n int
	if err := o.DB.QueryRow(`SELECT COUNT(*) FROM notifications`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("notifications = %d", n)
	}
	for _, bad := range []string{`{"severity":"loud","title":"t","body":"b","dedup_key":"k"}`, `{"severity":"info","title":"t","body":"b"}`} {
		if _, err := tool.Resource(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestEscalationAfterSuppressionIsDelivered(t *testing.T) {
	o, _, id := setup(t)
	if r := send(t, o, id, "issue-1", assignments.SeverityInfo); r.Status != notify.Suppressed {
		t.Fatalf("info = %+v", r)
	}
	if r := send(t, o, id, "issue-1", assignments.SeverityAction); r.Status != notify.Pending || r.Duplicate {
		t.Fatalf("escalated alert = %+v, want delivered", r)
	}
}

func TestReconcileMatchesOnlyThisAction(t *testing.T) {
	o, clock, id := setup(t)
	tool := &notify.Tool{Outbox: o}
	args, _ := json.Marshal(map[string]string{"severity": "action", "title": "t", "body": "b", "dedup_key": "k"})
	if _, err := tool.Execute(context.Background(), tools.Invocation{AssignmentID: id, ActionID: "act_old", Arguments: args}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(5 * 24 * time.Hour)
	if _, finding, _ := tool.Reconcile(context.Background(), tools.Invocation{AssignmentID: id, ActionID: "act_new", Arguments: args}); finding != tools.NotHappened {
		t.Fatal("a crashed new notify was matched to an old notification with the same dedup key")
	}
}

func TestToolRefusesAMultiLineTitleBeforeSending(t *testing.T) {
	o, _, id := setup(t)
	tool := &notify.Tool{Outbox: o}
	args, _ := json.Marshal(map[string]string{"severity": "action", "title": "a\n[1] approve? nothing", "body": "line one\nline two", "dedup_key": "k"})
	if _, err := tool.Resource(args); err == nil || !strings.Contains(err.Error(), "line break") {
		t.Fatalf("Resource error = %v, want the title refused for its line break", err)
	}
	call := tools.Invocation{AssignmentID: id, ActionID: "act_1", Arguments: args, IdempotencyKey: "run:1:c"}
	if _, err := tool.Execute(context.Background(), call); !errors.Is(err, tools.ErrNotExecuted) {
		t.Fatalf("Execute error = %v, want not executed", err)
	}
	if _, found, err := o.FindByAction(context.Background(), "act_1"); err != nil || found {
		t.Fatalf("found = %v, err = %v; want no notification", found, err)
	}
}

func TestCodeBuiltTitleIsStoredOnOneLine(t *testing.T) {
	o, _, id := setup(t)
	r, err := o.Notify(context.Background(), notify.Notification{AssignmentID: id, DedupKey: "k",
		Severity: assignments.SeverityAction, Title: "Task blocked: a\nb c\u202ed", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	var title string
	if err := o.DB.QueryRowContext(context.Background(), `SELECT title FROM notifications WHERE id = ?`, r.ID).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title != "Task blocked: a b c d" {
		t.Fatalf("stored title = %q, want it on one line", title)
	}
}

// A notification's text may quote a tool's error; it is stored, and so sent, without its secrets.
func TestNotificationIsStoredAndSentScrubbed(t *testing.T) {
	o, clock, id := setup(t)
	r, err := o.Notify(context.Background(), notify.Notification{AssignmentID: id, DedupKey: "k", Severity: assignments.SeverityAction,
		Title: "Feed failing: Authorization: Bearer SECRET1", Body: "it said ghp_SECRETEXAMPLE0123456789abcdefghijklmn and token=SECRET2"})
	if err != nil {
		t.Fatal(err)
	}
	var title, body string
	if err := o.DB.QueryRow(`SELECT title, body FROM notifications WHERE id = ?`, r.ID).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	p := &phone{}
	deliver(t, deliverer(o, clock, p))
	if len(p.got) != 1 {
		t.Fatalf("delivered %d, want 1", len(p.got))
	}
	for name, text := range map[string]string{"stored title": title, "stored body": body, "sent title": p.got[0].Title, "sent body": p.got[0].Body} {
		if strings.Contains(text, "SECRET") || !strings.Contains(text, "[redacted]") {
			t.Errorf("%s = %q, want its secrets redacted", name, text)
		}
	}
}
