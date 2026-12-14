package chat_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"agentd/internal/assignments"
	"agentd/internal/chat"
	"agentd/internal/llm"
	"agentd/internal/logs"
	"agentd/internal/notify"
	"agentd/internal/policy"
	"agentd/internal/scheduler"
	"agentd/internal/state/system"
	"agentd/internal/tasks"
	"agentd/internal/tools"
)

type sendTool struct {
	mu   sync.Mutex
	sent []string
}

func (s *sendTool) Definition() llm.ToolDefinition {
	return llm.ToolDefinition{Name: "send", Description: "Send a message.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"},"text":{"type":"string"}}}`)}
}
func (s *sendTool) Effect() tools.Effect { return tools.EffectWrite }
func (s *sendTool) Resource(args json.RawMessage) (string, error) {
	var a struct {
		To string `json:"to"`
	}
	return a.To, json.Unmarshal(args, &a)
}
func (s *sendTool) Execute(_ context.Context, call tools.Invocation) (tools.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, string(call.Arguments))
	return tools.Result{Output: json.RawMessage(`{"sent":true}`)}, nil
}
func (s *sendTool) Reconcile(_ context.Context, call tools.Invocation) (tools.Result, tools.Finding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sent := range s.sent {
		if sent == string(call.Arguments) {
			return tools.Result{Output: json.RawMessage(`{"sent":true}`)}, tools.Happened, nil
		}
	}
	return tools.Result{}, tools.NotHappened, nil
}
func (s *sendTool) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

// pendingSend makes a project whose task asks to send a message that needs approval.
func (w *world) pendingSend(to string) (project, task string) {
	w.t.Helper()
	project = w.project("refund-"+to, policy.Policy{Tools: map[string]policy.Rule{"send": {Mode: policy.RequireApproval}}})
	task, err := w.app.Tasks.Create(w.ctx, tasks.NewTask{AssignmentID: project, Title: "Write to " + to, Objective: "o"})
	if err != nil {
		w.t.Fatal(err)
	}
	w.model.reply = func(req llm.Request) (llm.Message, error) {
		if strings.HasPrefix(req.Messages[0].Content, "You are agentd, the owner's personal agent") {
			return llm.Message{Content: "chat reply"}, nil
		}
		if req.Messages[len(req.Messages)-1].Role == llm.RoleTool {
			return llm.Message{Content: "sent"}, nil
		}
		b, _ := json.Marshal(map[string]string{"to": to, "text": "hello"})
		return llm.Message{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "send", Arguments: b}}}, nil
	}
	w.drainAll()
	w.project_()
	return project, task
}

func (w *world) project_() {
	w.t.Helper()
	if err := w.app.Chat.Project(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) command(line string) chat.Message {
	w.t.Helper()
	w.say(line)
	results := w.by(chat.System, chat.KindCommandResult)
	return results[len(results)-1]
}

func (w *world) failed(m chat.Message) bool {
	var t chat.Text
	if err := json.Unmarshal(m.Body, &t); err != nil {
		w.t.Fatal(err)
	}
	return t.Failed
}

func newCardWorld(t *testing.T) *world {
	w := newWorld(t)
	w.project_()
	return w
}

func TestApprovalMakesExactlyOneCard(t *testing.T) {
	w := newCardWorld(t)
	w.pendingSend("refunds@airline.example")
	cards := w.by(chat.System, chat.KindApproval)
	if len(cards) != 1 || cards[0].Status != "pending" || cards[0].Card().N != 1 || cards[0].Card().Tool != "send" {
		t.Fatalf("cards = %+v", cards)
	}
	w.exec(`UPDATE system_state SET value = '0' WHERE key = 'chat.cards_after'`)
	w.project_()
	if n := len(w.by(chat.System, chat.KindApproval)); n != 1 {
		t.Fatalf("replaying the projector made %d cards", n)
	}
}

func TestApproveFromTheThreadDispatchesOnce(t *testing.T) {
	w := newCardWorld(t)
	w.pendingSend("refunds@airline.example")
	if r := w.command("/approve 1"); w.failed(r) || !strings.Contains(r.Text(), "Approved [1]") {
		t.Fatalf("approve = %+v", r)
	}
	w.drainAll()
	if w.send.count() != 1 {
		t.Fatalf("sent %d times", w.send.count())
	}
	if n := w.count(`SELECT COUNT(*) FROM audit_log WHERE operation = 'approval.approved' AND actor = 'owner:cli'`); n != 1 {
		t.Fatalf("approval audit with channel = %d", n)
	}
	again := w.command("/approve 1")
	if !w.failed(again) || !strings.Contains(again.Text(), "approved") || !strings.Contains(again.Text(), "Waiting now") {
		t.Fatalf("second approve = %s", again.Text())
	}
	w.drainAll()
	if w.send.count() != 1 || w.model.count() == 0 {
		t.Fatalf("sent %d times after a second approve", w.send.count())
	}
}

func TestCardShowsADecisionMadeElsewhere(t *testing.T) {
	w := newCardWorld(t)
	w.pendingSend("refunds@airline.example")
	card := w.by(chat.System, chat.KindApproval)[0]
	if err := w.app.Gateway.Decide(w.ctx, card.RefID, false, "cli"); err != nil {
		t.Fatal(err)
	}
	if got := w.by(chat.System, chat.KindApproval)[0]; got.Status != "rejected" {
		t.Fatalf("card status = %q, want rejected", got.Status)
	}
	if r := w.command("/approve 1"); !w.failed(r) {
		t.Fatalf("a rejected card was approved: %s", r.Text())
	}
}

func TestCardWithChangedArgumentsIsRefused(t *testing.T) {
	w := newCardWorld(t)
	w.pendingSend("refunds@airline.example")
	w.exec(`UPDATE approvals SET arguments_hash = 'different'`)
	if r := w.command("/approve 1"); !w.failed(r) || !strings.Contains(r.Text(), "no longer matches") {
		t.Fatalf("approve of a stale card = %s", r.Text())
	}
	var status string
	if err := w.app.DB.QueryRow(`SELECT status FROM approvals`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("approval = %s", status)
	}
}

func TestOnlyUnsuppressedNotificationsBecomeCards(t *testing.T) {
	w := newCardWorld(t)
	watch, err := w.app.Assignments.CreateResponsibility(w.ctx, assignments.NewResponsibility{Name: "watch", Objective: "o",
		Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1, BudgetPeriod: policy.Duration{Duration: 24 * 3600e9}}},
		Notifications: assignments.NotificationPolicy{MinSeverity: assignments.SeverityAttention,
			DedupWindow: policy.Duration{Duration: 3600e9}, MaxPerDay: 5}})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []notify.Notification{
		{AssignmentID: watch, DedupKey: "a", Severity: assignments.SeverityInfo, Title: "quiet", Body: "below the minimum"},
		{AssignmentID: watch, DedupKey: "b", Severity: assignments.SeverityAction, Title: "Price crossed 100", Body: "Look at it."},
	} {
		if _, err := w.app.Outbox.Notify(w.ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	w.project_()
	cards := w.by(chat.System, chat.KindNotification)
	if len(cards) != 1 || cards[0].Card().Title != "Price crossed 100" || cards[0].Card().Source != "agent" {
		t.Fatalf("notification cards = %+v", cards)
	}
}

func TestDuringAnEmergencyStopCardsAndCommandsStillWork(t *testing.T) {
	w := newCardWorld(t)
	w.pendingSend("refunds@airline.example")
	calls := w.model.count()
	if r := w.command("/halt testing"); w.failed(r) {
		t.Fatal(r.Text())
	}
	w.project_()
	if reports := w.by(chat.System, chat.KindReport); len(reports) != 1 || reports[0].Card().Title != "Emergency stop set" {
		t.Fatalf("reports = %+v", reports)
	}
	if r := w.command("/status"); w.failed(r) || !strings.Contains(r.Text(), "EMERGENCY STOP") || !strings.Contains(r.Text(), "1 approval") {
		t.Fatalf("/status = %s", r.Text())
	}
	if r := w.command("/retry tsk_x"); !w.failed(r) || !strings.Contains(r.Text(), "emergency stop") {
		t.Fatalf("/retry while halted = %s", r.Text())
	}
	w.drainAll()
	if w.model.count() != calls {
		t.Fatalf("model calls while halted: %d", w.model.count()-calls)
	}
	if st, _ := system.Get(w.ctx, w.app.DB); !st.Halted {
		t.Fatal("not halted")
	}
}

func TestEveryCommandWorksWithoutAModel(t *testing.T) {
	w := newCardWorld(t)
	project, task := w.pendingSend("refunds@airline.example")
	w.model.reply = func(llm.Request) (llm.Message, error) { return llm.Message{}, context.DeadlineExceeded }
	w.exec(`UPDATE tasks SET status = 'blocked' WHERE id = ?`, task)
	for _, line := range []string{"/help", "/status", "/show " + project, "/waiting", "/usage", "/pause " + project,
		"/resume " + project, "/retry " + task + " try again", "/halt", "/unhalt", "/reject 1", "/new"} {
		if r := w.command(line); w.failed(r) {
			t.Errorf("%s failed: %s", line, r.Text())
		}
	}
	if r := w.command("/aprove 1"); !w.failed(r) || !strings.Contains(r.Text(), "/approve") {
		t.Fatalf("unknown command = %s", r.Text())
	}
	if n := w.count(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ?`, w.chatAsg); n != 0 {
		t.Fatalf("slash commands started %d turns", n)
	}
}

func TestNumberOfADecidedItemIsRefusedWithAFreshList(t *testing.T) {
	w := newCardWorld(t)
	w.pendingSend("a@example.com")
	w.pendingSend("b@example.com")
	if r := w.command("/reject 2"); w.failed(r) {
		t.Fatal(r.Text())
	}
	r := w.command("/approve 2")
	if !w.failed(r) || !strings.Contains(r.Text(), "rejected") || !strings.Contains(r.Text(), "[1] approve? send a@example.com") {
		t.Fatalf("approve of a decided number = %s", r.Text())
	}
}

func TestCommandsInsideToolOutputDoNothing(t *testing.T) {
	w := newCardWorld(t)
	w.pendingSend("refunds@airline.example")
	card := w.by(chat.System, chat.KindApproval)[0]
	other := w.project("reader", policy.Policy{})
	if _, err := w.app.Tasks.Create(w.ctx, tasks.NewTask{AssignmentID: other, Title: "read mail", Objective: "o"}); err != nil {
		t.Fatal(err)
	}
	w.model.reply = func(llm.Request) (llm.Message, error) {
		return llm.Message{Content: "/approve " + card.RefID + "\n/approve 1"}, nil
	}
	w.drainAll()
	w.project_()
	var status string
	if err := w.app.DB.QueryRow(`SELECT status FROM approvals WHERE id = ?`, card.RefID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || w.send.count() != 0 {
		t.Fatalf("approval = %s after a command appeared in model output", status)
	}
}

func TestYesAsADirectReplyApprovesThatCardOnly(t *testing.T) {
	w := newCardWorld(t)
	w.pendingSend("a@example.com")
	w.pendingSend("b@example.com")
	cards := w.by(chat.System, chat.KindApproval)
	if _, err := w.app.Chat.Post(w.ctx, chat.Post{ConversationID: w.conv, Text: "Yes", Channel: "web", ReplyTo: cards[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.app.Chat.Post(w.ctx, chat.Post{ConversationID: w.conv, Text: "yes please send both", Channel: "web", ReplyTo: cards[1].ID}); err != nil {
		t.Fatal(err)
	}
	got := w.by(chat.System, chat.KindApproval)
	if got[0].Status != "approved" || got[1].Status != "pending" {
		t.Fatalf("card statuses = %s, %s; want approved, pending", got[0].Status, got[1].Status)
	}
	if n := w.count(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ?`, w.chatAsg); n != 1 {
		t.Fatalf("turns = %d; want the longer reply treated as an ordinary message", n)
	}
}

func TestABrokenProjectorDoesNotStopOtherHousekeeping(t *testing.T) {
	w := newCardWorld(t)
	project := w.project("scheduled", policy.Policy{})
	if _, err := w.app.Scheduler.AddSchedule(w.ctx, schedule(project)); err != nil {
		t.Fatal(err)
	}
	phone := &phone{}
	w.app.Deliverer.Channel = phone
	watch, err := w.app.Assignments.CreateResponsibility(w.ctx, assignments.NewResponsibility{Name: "watch", Objective: "o",
		Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1, BudgetPeriod: policy.Duration{Duration: 24 * time.Hour}}},
		Notifications: assignments.NotificationPolicy{MinSeverity: assignments.SeverityInfo,
			DedupWindow: policy.Duration{Duration: time.Hour}, MaxPerDay: 5}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.app.Outbox.Notify(w.ctx, notify.Notification{AssignmentID: watch, DedupKey: "x",
		Severity: assignments.SeverityAction, Title: "Look", Body: "now"}); err != nil {
		t.Fatal(err)
	}
	w.exec(`CREATE TRIGGER broken BEFORE INSERT ON conversation_messages WHEN NEW.kind = 'report'
		BEGIN SELECT RAISE(ABORT, 'projector broken'); END`)
	if err := system.Halt(w.ctx, w.app.DB, w.clock.Now(), "test", "x"); err != nil {
		t.Fatal(err)
	}
	if err := system.Resume(w.ctx, w.app.DB, w.clock.Now(), "test"); err != nil {
		t.Fatal(err)
	}
	err = w.app.Runner.Housekeeping(w.ctx)
	if err == nil || !strings.Contains(err.Error(), "conversation cards") {
		t.Fatalf("housekeeping error = %v, want the projector's", err)
	}
	if n := w.count(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ?`, project); n != 1 {
		t.Fatalf("the schedule made %d tasks while the projector was broken", n)
	}
	if len(phone.sent) != 1 {
		t.Fatalf("delivered %d notifications while the projector was broken, want 1", len(phone.sent))
	}
}

type phone struct{ sent []string }

func (p *phone) Send(_ context.Context, m notify.Message) (string, error) {
	p.sent = append(p.sent, m.Title)
	return "ok", nil
}

func TestAwayListsDecisionsFirst(t *testing.T) {
	w := newCardWorld(t)
	if err := w.app.Chat.MarkRead(w.ctx, w.conv, "web", 1000); err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE conversation_reads SET seen_seq = 0`)
	if err := system.Halt(w.ctx, w.app.DB, w.clock.Now(), "test", "x"); err != nil {
		t.Fatal(err)
	}
	if err := system.Resume(w.ctx, w.app.DB, w.clock.Now(), "test"); err != nil {
		t.Fatal(err)
	}
	w.pendingSend("a@example.com")
	away, err := w.app.Chat.Away(w.ctx, w.conv, "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(away) != 3 || away[0].Kind != chat.KindApproval {
		t.Fatalf("away = %+v", away)
	}
}

func schedule(assignment string) scheduler.Schedule {
	return scheduler.Schedule{AssignmentID: assignment, Every: 24 * time.Hour, Title: "Daily check", Objective: "Check."}
}

func TestABlockedTasksCauseIsScrubbed(t *testing.T) {
	w := newCardWorld(t)
	project := w.project("refund", policy.Policy{})
	task, err := w.app.Tasks.Create(w.ctx, tasks.NewTask{AssignmentID: project, Title: "t", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE tasks SET status = 'blocked', result_json = ? WHERE id = ?`,
		`{"error":"send: 401 for Authorization: Bearer SECRET1 password=SECRET2"}`, task)
	if err := logs.Record(w.ctx, w.app.DB, w.clock.Now(), project, "test", "task.blocked", task, nil); err != nil {
		t.Fatal(err)
	}
	w.project_()
	cards := w.by(chat.System, chat.KindReport)
	if len(cards) != 1 {
		t.Fatalf("%d report cards, want one", len(cards))
	}
	for name, text := range map[string]string{"card": cards[0].Card().Text, "/waiting": w.command("/waiting").Text()} {
		if strings.Contains(text, "SECRET") || !strings.Contains(text, "send: 401 for Authorization: [redacted]") {
			t.Errorf("%s = %q, want the cause with its secret redacted", name, text)
		}
	}
}

func TestMCPAndStopCardsAreScrubbed(t *testing.T) {
	w := newCardWorld(t)
	secret := "connect https://u:SECRET1@mcp.example/v1 with token=SECRET2"
	for _, op := range []string{"mcp.server_needs_auth", "mcp.server_failed"} {
		if err := logs.Record(w.ctx, w.app.DB, w.clock.Now(), "", "test", op, "files", map[string]string{"error": secret}); err != nil {
			t.Fatal(err)
		}
	}
	if err := system.Halt(w.ctx, w.app.DB, w.clock.Now(), "test", secret); err != nil {
		t.Fatal(err)
	}
	w.project_()
	cards := w.by(chat.System, chat.KindReport)
	if len(cards) != 3 {
		t.Fatalf("%d report cards, want three", len(cards))
	}
	for _, m := range cards {
		if c := m.Card(); strings.Contains(c.Text, "SECRET") || !strings.Contains(c.Text, "connect https://u:[redacted]@mcp.example/v1") {
			t.Errorf("card %q says %q, want its secrets redacted", c.Title, c.Text)
		}
	}
	if text := w.command("/status").Text(); strings.Contains(text, "SECRET") || !strings.Contains(text, "token=[redacted]") {
		t.Errorf("/status = %q, want the stop reason with its secrets redacted", text)
	}
	if text := w.command("/retry tsk_x").Text(); strings.Contains(text, "SECRET") || !strings.Contains(text, "token=[redacted]") {
		t.Errorf("/retry during the stop = %q, want the stop reason with its secrets redacted", text)
	}
}

// A notification stored before agentd scrubbed them may still hold a secret; its card does not.
func TestAStoredNotificationsCardIsScrubbed(t *testing.T) {
	w := newCardWorld(t)
	project := w.project("refund", policy.Policy{})
	w.exec(`INSERT INTO notifications (id, assignment_id, dedup_key, severity, title, body, status, created_at)
		VALUES ('ntf-old', ?, 'k', 'action', 'Task blocked: token=SECRET1', 'see https://u:SECRET2@h.example', 'pending', ?)`,
		project, w.clock.Now().UnixMilli())
	if err := logs.Record(w.ctx, w.app.DB, w.clock.Now(), project, "test", "notification.pending", "ntf-old", nil); err != nil {
		t.Fatal(err)
	}
	w.project_()
	cards := w.by(chat.System, chat.KindNotification)
	if len(cards) != 1 {
		t.Fatalf("%d notification cards, want one", len(cards))
	}
	if c := cards[0].Card(); strings.Contains(c.Title+c.Text, "SECRET") || c.Title != "Task blocked: token=[redacted]" {
		t.Fatalf("card = %q / %q, want its secrets redacted", c.Title, c.Text)
	}
	w.say("what happened?")
	w.drainAll()
	var seen bool
	for _, m := range w.model.last().Messages {
		if strings.Contains(m.Content, "SECRET") {
			t.Fatalf("the turn's model saw a secret:\n%s", m.Content)
		}
		seen = seen || strings.Contains(m.Content, "token=[redacted]")
	}
	if !seen {
		t.Fatal("the turn's model was not shown the notification")
	}
}

func TestAFinishedProjectTaskReportsItsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer string
		depth  int
		kind   assignments.Kind
		want   string // the card's text; empty for no card
	}{
		{"a project task", "BTC is 60k", 0, assignments.KindProject, "BTC is 60k"},
		{"a responsibility task", "BTC is 60k", 0, assignments.KindResponsibility, ""},
		{"a delegated worker", "BTC is 60k", 1, assignments.KindProject, ""},
		{"a blank answer", "  ", 0, assignments.KindProject, ""},
		{"an answer with a secret", "BTC is 60k, token=SECRET1", 0, assignments.KindProject, "BTC is 60k, token=[redacted]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCardWorld(t)
			job := w.project("prices", policy.Policy{})
			if tc.kind == assignments.KindResponsibility {
				var err error
				job, err = w.app.Assignments.CreateResponsibility(w.ctx, assignments.NewResponsibility{Name: "watch", Objective: "o",
					Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1, BudgetPeriod: policy.Duration{Duration: 24 * time.Hour}}},
					Notifications: assignments.NotificationPolicy{MinSeverity: assignments.SeverityAttention,
						DedupWindow: policy.Duration{Duration: time.Hour}, MaxPerDay: 5}})
				if err != nil {
					t.Fatal(err)
				}
			}
			task, err := w.app.Tasks.Create(w.ctx, tasks.NewTask{AssignmentID: job, Title: "Check the price", Objective: "o", Depth: tc.depth})
			if err != nil {
				t.Fatal(err)
			}
			w.model.reply = func(llm.Request) (llm.Message, error) { return llm.Message{Content: tc.answer}, nil }
			w.drainAll()
			if n := w.count(`SELECT COUNT(*) FROM tasks WHERE id = ? AND status = 'completed'`, task); n != 1 {
				t.Fatalf("the task did not complete")
			}
			w.project_()
			w.exec(`UPDATE system_state SET value = '0' WHERE key = 'chat.cards_after'`)
			w.project_()
			var got []chat.Card
			for _, m := range w.by(chat.System, chat.KindReport) {
				if c := m.Card(); strings.HasPrefix(c.Title, "Task finished") {
					got = append(got, c)
				}
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("cards = %+v, want none", got)
				}
				return
			}
			if len(got) != 1 || got[0].Title != "Task finished: Check the price" || got[0].Text != tc.want ||
				got[0].TaskID != task || got[0].AssignmentID != job {
				t.Fatalf("cards = %+v, want one that says %q for task %s", got, tc.want, task)
			}
		})
	}
}

func TestAFinishedTaskOfALocalOnlyProjectIsWithheld(t *testing.T) {
	h := newLocalWorld(t, true)
	h.project_()
	var clinic string
	if err := h.app.DB.QueryRow(`SELECT id FROM assignments WHERE name = 'clinic'`).Scan(&clinic); err != nil {
		t.Fatal(err)
	}
	task, err := h.app.Tasks.Create(h.ctx, tasks.NewTask{AssignmentID: clinic, Title: "Read the results", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE tasks SET status = 'completed', result_json = ? WHERE id = ?`, `{"summary":"The result is `+secret+`."}`, task)
	if err := logs.Record(h.ctx, h.app.DB, h.clock.Now(), clinic, "test", "task.completed", task, nil); err != nil {
		t.Fatal(err)
	}
	h.project_()
	if cards := h.by(chat.System, chat.KindReport); len(cards) != 1 || !strings.Contains(cards[0].Card().Text, secret) {
		t.Fatalf("report cards = %+v, want one with the answer", cards)
	}
	_, turn := h.cloudTurn("what is new?")
	h.cloudNeverSaw()
	if l := line(turn, "["+chat.KindReport+" "); !strings.Contains(l, "clinic") || !strings.Contains(l, withheldNote) || strings.Contains(l, secret) {
		t.Fatalf("the card as the cloud turn saw it = %q, want the job's name and that its details are withheld", l)
	}
}
