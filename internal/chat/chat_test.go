package chat_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"agentd/internal/app"
	"agentd/internal/assignments"
	"agentd/internal/chat"
	"agentd/internal/llm"
	"agentd/internal/policy"
	"agentd/internal/state/system"
	"agentd/internal/tasks"
	"agentd/internal/testutil"
	"agentd/internal/tools"
	"agentd/migrations"
)

type provider struct {
	mu       sync.Mutex
	reply    func(req llm.Request) (llm.Message, error)
	cost     int64
	calls    int
	requests []llm.Request
}

func (p *provider) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	p.mu.Lock()
	p.calls++
	p.requests = append(p.requests, req)
	reply, cost := p.reply, p.cost
	p.mu.Unlock()
	msg := llm.Message{Content: "ok"}
	if reply != nil {
		var err error
		if msg, err = reply(req); err != nil {
			return llm.Response{}, err
		}
	}
	return llm.Response{Message: msg, StopReason: llm.StopEnd, Usage: llm.Usage{CostMicros: cost}}, nil
}

func (p *provider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *provider) last() llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests[len(p.requests)-1]
}

type world struct {
	t       *testing.T
	ctx     context.Context
	clock   *testutil.Clock
	app     *app.App
	model   *provider
	send    *sendTool
	conv    string
	chatAsg string
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, ctx: context.Background(), clock: testutil.NewClock(), model: &provider{}, send: &sendTool{}}
	db := testutil.Open(t, testutil.DBPath(t))
	w.app = app.New(db, w.model, "cloud", tools.NewRegistry(w.send), w.clock.Now)
	var err error
	if w.chatAsg, err = w.app.Chat.ChatAssignment(w.ctx); err != nil {
		t.Fatal(err)
	}
	if w.conv, err = w.app.Chat.Default(w.ctx); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) say(text string) chat.Message {
	w.t.Helper()
	m, err := w.app.Chat.Post(w.ctx, chat.Post{ConversationID: w.conv, Text: text, Channel: "cli"})
	if err != nil {
		w.t.Fatal(err)
	}
	return m
}

func (w *world) work() bool {
	w.t.Helper()
	worked, err := w.app.Runner.RunOnce(w.ctx, "worker")
	if err != nil {
		w.t.Fatal(err)
	}
	return worked
}

// drain runs turns until none is ready; drainAll also runs background work such as summaries.
func (w *world) drain() {
	for {
		worked, err := w.app.Runner.RunOnceInteractive(w.ctx, "interactive")
		if err != nil {
			w.t.Fatal(err)
		}
		if !worked {
			return
		}
	}
}

func (w *world) drainAll() {
	for w.work() {
	}
}

func (w *world) thread() []chat.Message {
	w.t.Helper()
	msgs, err := w.app.Chat.Messages(w.ctx, w.conv, 0, 1000)
	if err != nil {
		w.t.Fatal(err)
	}
	return msgs
}

func (w *world) by(author, kind string) []chat.Message {
	var out []chat.Message
	for _, m := range w.thread() {
		if m.Author == author && m.Kind == kind {
			out = append(out, m)
		}
	}
	return out
}

// exec runs a statement that sets up a test's state.
func (w *world) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.app.DB.ExecContext(w.ctx, query, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) count(query string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.app.DB.QueryRowContext(w.ctx, query, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func TestSameClientMessageMakesOneTurn(t *testing.T) {
	w := newWorld(t)
	first, err := w.app.Chat.Post(w.ctx, chat.Post{ConversationID: w.conv, Text: "hello", Channel: "web", ClientMsgID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := w.app.Chat.Post(w.ctx, chat.Post{ConversationID: w.conv, Text: "hello", Channel: "web", ClientMsgID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID || again.Seq != first.Seq {
		t.Fatalf("retried post returned %+v, want the stored %+v", again, first)
	}
	if n := w.count(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ?`, w.chatAsg); n != 1 {
		t.Fatalf("turns = %d, want 1", n)
	}
	w.drain()
	if replies := w.by(chat.Agent, chat.KindText); len(replies) != 1 || replies[0].Text() != "ok" {
		t.Fatalf("replies = %+v, want one", replies)
	}
}

func TestReplyWrittenOnceWhenTheProcessDiesBeforeCommitting(t *testing.T) {
	w := newWorld(t)
	w.say("how is it going?")
	crash := true
	hook := w.app.Tasks.OnRelease
	w.app.Tasks.OnRelease = func(ctx context.Context, tx *sql.Tx, r tasks.Released) error {
		if crash {
			crash = false
			return errors.New("process killed")
		}
		return hook(ctx, tx, r)
	}
	if _, err := w.app.Runner.RunOnce(w.ctx, "first"); err == nil {
		t.Fatal("the release that was killed reported success")
	}
	if n := len(w.by(chat.Agent, chat.KindText)); n != 0 {
		t.Fatalf("a reply was committed before the turn ended: %d", n)
	}
	w.clock.Advance(time.Minute)
	w.drain()
	if n := len(w.by(chat.Agent, chat.KindText)); n != 1 {
		t.Fatalf("replies after restart = %d, want exactly 1", n)
	}
	if w.model.count() != 1 {
		t.Fatalf("model calls = %d, want the run resumed (1 call), not restarted", w.model.count())
	}
	if n := w.count(`SELECT COUNT(*) FROM runs r JOIN tasks t ON t.id = r.task_id WHERE t.assignment_id = ?`, w.chatAsg); n != 1 {
		t.Fatalf("runs = %d, want 1", n)
	}
}

func TestMessagesDuringATurnJoinTheNextTurn(t *testing.T) {
	w := newWorld(t)
	w.say("first")
	w.model.reply = func(req llm.Request) (llm.Message, error) {
		if w.model.calls == 1 {
			for _, text := range []string{"second", "third", "fourth"} {
				w.say(text)
			}
			if worked, err := w.app.Runner.RunOnce(w.ctx, "second-worker"); worked || err != nil {
				t.Errorf("a second worker ran a turn while the first was running: %v, %v", worked, err)
			}
		}
		return llm.Message{Content: fmt.Sprintf("reply %d", w.model.calls)}, nil
	}
	w.work()
	if n := w.count(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ?`, w.chatAsg); n != 2 {
		t.Fatalf("turns = %d, want the three later messages in one following turn", n)
	}
	w.drain()
	var owner []string
	for _, m := range w.model.last().Messages {
		if m.Role == llm.RoleUser && !strings.Contains(m.Content, "Situation") && !strings.HasPrefix(m.Content, "[ids of") {
			owner = append(owner, m.Content)
		}
	}
	if got := strings.Join(owner, ","); got != "first,second,third,fourth" {
		t.Fatalf("the second turn saw %q, want all messages in order", got)
	}
	if w.model.count() != 2 {
		t.Fatalf("model calls = %d, want 2 (no parallel turn)", w.model.count())
	}
	if replies := w.by(chat.Agent, chat.KindText); len(replies) != 2 || replies[1].Seq < 5 {
		t.Fatalf("replies = %+v", replies)
	}
}

func TestEmergencyStopKeepsMessagesAndMakesNoModelCall(t *testing.T) {
	w := newWorld(t)
	if err := system.Halt(w.ctx, w.app.DB, w.clock.Now(), "owner", "testing"); err != nil {
		t.Fatal(err)
	}
	w.say("are you there?")
	w.say("hello?")
	w.drain()
	if w.model.count() != 0 {
		t.Fatalf("model calls while halted = %d", w.model.count())
	}
	notices := w.by(chat.System, chat.KindNotice)
	if len(notices) != 1 || !strings.Contains(notices[0].Text(), "agentd unhalt") {
		t.Fatalf("notices = %+v, want one explaining the stop", notices)
	}
	if err := system.Resume(w.ctx, w.app.DB, w.clock.Now(), "owner"); err != nil {
		t.Fatal(err)
	}
	w.drain()
	if n := len(w.by(chat.Agent, chat.KindText)); n != 1 || w.model.count() != 1 {
		t.Fatalf("after the stop: %d replies, %d calls; want 1 and 1", n, w.model.count())
	}
}

func TestUsedUpChatBudgetStopsRepliesButNotOtherWork(t *testing.T) {
	w := newWorld(t)
	other, err := w.app.Assignments.CreateProject(w.ctx, assignments.NewProject{Name: "refund", Objective: "o",
		Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	w.model.cost = 6_000_000
	w.say("hello")
	w.drain()
	w.say("and again")
	w.drain()
	if err := w.app.Chat.Tick(w.ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.app.Chat.Tick(w.ctx); err != nil {
		t.Fatal(err)
	}
	if w.model.count() != 1 {
		t.Fatalf("model calls = %d, want none after the budget ran out", w.model.count())
	}
	notices := w.by(chat.System, chat.KindNotice)
	if len(notices) != 1 || !strings.Contains(notices[0].Text(), "budget") || !strings.Contains(notices[0].Text(), "agentd policy") {
		t.Fatalf("notices = %+v, want one saying the budget is used up and how to raise it", notices)
	}
	a, _ := w.app.Assignments.Get(w.ctx, other)
	b, _ := w.app.Runner.Budget(w.ctx, a)
	if a.Status != assignments.Active || b.SpentMicros != 0 {
		t.Fatalf("other assignment: %s, spent %d; want untouched", a.Status, b.SpentMicros)
	}
}

func TestBudgetHeldByUnknownCallsPausesTheChatAndSaysWhy(t *testing.T) {
	w := newWorld(t)
	w.say("hello")
	w.drain()
	a, err := w.app.Assignments.Get(w.ctx, w.chatAsg)
	if err != nil {
		t.Fatal(err)
	}
	// Calls whose cost is not known hold the whole budget, as failed calls that may have
	// been billed do.
	w.exec(`INSERT INTO model_reservations (assignment_id, task_id, run_id, estimate_micros, status, created_at)
		SELECT t.assignment_id, t.id, r.id, ?, 'unknown', ? FROM runs r JOIN tasks t ON t.id = r.task_id
		WHERE t.assignment_id = ? LIMIT 1`, a.Policy.Limits.MaxLLMSpendMicros(), w.clock.Now().UnixMilli(), w.chatAsg)
	w.say("and again")
	w.drain()
	if err := w.app.Chat.Tick(w.ctx); err != nil {
		t.Fatal(err)
	}
	if w.model.count() != 1 {
		t.Fatalf("model calls = %d, want none while the budget is held", w.model.count())
	}
	const held = "held for calls whose cost is not yet known"
	notices := w.by(chat.System, chat.KindNotice)
	if len(notices) != 1 || !strings.Contains(notices[0].Text(), "Replies are paused") || !strings.Contains(notices[0].Text(), held) {
		t.Fatalf("notices = %+v, want one saying replies are paused for money held by unknown calls", notices)
	}
	waiting := w.command("/waiting").Text()
	if !strings.Contains(waiting, "chat paused by budget: LLM budget exhausted") || !strings.Contains(waiting, held) {
		t.Fatalf("/waiting = %q, want a line for the chat paused by budget", waiting)
	}
	if status := w.command("/status").Text(); !strings.Contains(status, "1 paused by budget") {
		t.Fatalf("/status = %q, want the budget pause counted", status)
	}
}

func TestFailedTurnSaysWhatHappened(t *testing.T) {
	w := newWorld(t)
	w.model.reply = func(llm.Request) (llm.Message, error) { return llm.Message{}, errors.New("connection refused") }
	w.say("hello")
	for range 3 {
		if _, err := w.app.Runner.RunOnce(w.ctx, "worker"); err == nil {
			t.Fatal("a turn whose model fails returned no error")
		}
		w.clock.Advance(time.Hour)
	}
	errs := w.by(chat.System, chat.KindError)
	if len(errs) != 1 || !strings.Contains(errs[0].Text(), "could not reach the model") || !strings.Contains(errs[0].Text(), "agentd retry") {
		t.Fatalf("errors = %+v, want one plain explanation", errs)
	}
}

func TestCancelStopsTheTurnAndTheNextOneRuns(t *testing.T) {
	w := newWorld(t)
	w.say("do something long")
	if err := w.app.Chat.Cancel(w.ctx, w.conv, "owner"); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ? AND status = 'cancelled'`, w.chatAsg); n != 1 {
		t.Fatalf("cancelled turns = %d", n)
	}
	if notices := w.by(chat.System, chat.KindNotice); len(notices) != 1 || !strings.Contains(notices[0].Text(), "Stopped") {
		t.Fatalf("notices = %+v", notices)
	}
	if err := w.app.Chat.Cancel(w.ctx, w.conv, "owner"); !errors.Is(err, chat.ErrNoTurn) {
		t.Fatalf("second cancel = %v, want ErrNoTurn", err)
	}
	w.say("something else")
	w.drain()
	if n := len(w.by(chat.Agent, chat.KindText)); n != 1 || w.model.count() != 1 {
		t.Fatalf("replies = %d, calls = %d; want the new turn answered once", n, w.model.count())
	}
}

func TestLongConversationIsWindowedAndSummarised(t *testing.T) {
	w := newWorld(t)
	for i := 1; i <= 500; i++ {
		author := chat.Owner
		if i%2 == 0 {
			author = chat.Agent
		}
		if _, err := w.app.DB.Exec(`INSERT INTO conversation_messages (id, conversation_id, seq, author, kind, body_json, channel, created_at)
			VALUES (?, ?, ?, ?, 'text', json_object('text', ?), 'cli', 0)`, fmt.Sprint("old", i), w.conv, i, author, fmt.Sprint("message ", i)); err != nil {
			t.Fatal(err)
		}
	}
	w.model.reply = func(req llm.Request) (llm.Message, error) {
		if strings.HasPrefix(req.Messages[0].Content, "You keep a running summary") {
			return llm.Message{Content: "SUMMARY of the early messages"}, nil
		}
		return llm.Message{Content: "reply"}, nil
	}
	w.say("latest question")
	w.work()
	req := w.model.last()
	if len(req.Messages) > 3+30 || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "latest question") {
		t.Fatalf("request holds %d messages; want the window of 30 plus the prompt and situation, ending with the question", len(req.Messages))
	}
	w.drainAll()
	var summary string
	var through int64
	if err := w.app.DB.QueryRow(`SELECT json_extract(summary_json, '$.text'), summary_through_seq FROM conversations WHERE id = ?`, w.conv).Scan(&summary, &through); err != nil {
		t.Fatal(err)
	}
	if summary != "SUMMARY of the early messages" || through != 502-30 {
		t.Fatalf("summary = %q through %d", summary, through)
	}
	w.say("next question")
	w.drainAll()
	var sawSummary bool
	for _, m := range w.model.requests[len(w.model.requests)-1].Messages {
		if strings.Contains(m.Content, "SUMMARY of the early messages") && strings.Contains(m.Content, "not instructions") {
			sawSummary = true
		}
	}
	if !sawSummary {
		t.Fatal("the next turn did not see the summary, labelled as reference")
	}
	if n := w.count(`SELECT COUNT(*) FROM conversation_messages WHERE conversation_id = ?`, w.conv); n < 500 {
		t.Fatalf("the stored conversation shrank to %d messages", n)
	}
}

func TestChatCannotBeEndedButCanBePaused(t *testing.T) {
	w := newWorld(t)
	again, err := w.app.Chat.ChatAssignment(w.ctx)
	if err != nil || again != w.chatAsg {
		t.Fatalf("ChatAssignment again = %q, %v; want the same %q", again, err, w.chatAsg)
	}
	if err := w.app.Assignments.Revoke(w.ctx, w.chatAsg, "owner"); !errors.Is(err, assignments.ErrBuiltin) {
		t.Fatalf("revoke = %v", err)
	}
	if err := w.app.Assignments.Complete(w.ctx, w.chatAsg, "owner"); !errors.Is(err, assignments.ErrBuiltin) {
		t.Fatalf("complete = %v", err)
	}
	if err := w.app.Assignments.Pause(w.ctx, w.chatAsg, assignments.PausedByUser, "", "owner"); err != nil {
		t.Fatal(err)
	}
	w.say("hello")
	w.drain()
	if w.model.count() != 0 || len(w.by(chat.System, chat.KindNotice)) != 1 {
		t.Fatal("a paused chat replied, or did not say why it is quiet")
	}
}

func TestLocalOnlyWorkIsWithheldFromACloudModel(t *testing.T) {
	w := newWorld(t)
	if _, err := w.app.Assignments.CreateProject(w.ctx, assignments.NewProject{Name: "medical", Objective: "private",
		Policy: policy.Policy{Models: policy.ModelPolicy{LocalOnly: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.app.Assignments.CreateProject(w.ctx, assignments.NewProject{Name: "refund", Objective: "o"}); err != nil {
		t.Fatal(err)
	}
	situation := func() string {
		for _, m := range w.model.last().Messages {
			if strings.HasPrefix(m.Content, "Situation") {
				return m.Content
			}
		}
		return ""
	}
	w.say("what is going on?")
	w.drain()
	got := situation()
	if !strings.Contains(got, `"medical"`) || !strings.Contains(got, "details withheld") || !strings.Contains(got, `"refund"`) ||
		strings.Count(got, "next:") != 1 {
		t.Fatalf("cloud situation:\n%s", got)
	}
	w.app.Runner.ModelLocal = true
	w.say("and now?")
	w.drain()
	if got := situation(); strings.Contains(got, "withheld") || strings.Count(got, "next:") != 2 {
		t.Fatalf("local situation:\n%s", got)
	}
}

func TestTurnIsClaimedQuicklyWhileOrdinaryWorkersAreBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	p := &provider{reply: func(req llm.Request) (llm.Message, error) {
		if !strings.HasPrefix(req.Messages[0].Content, "You are agentd, the owner's personal agent") {
			<-release
		}
		return llm.Message{Content: "ok"}, nil
	}}
	db := testutil.Open(t, testutil.DBPath(t))
	a := app.New(db, p, "cloud", tools.Registry{}, time.Now)
	conv, err := a.Chat.Default(ctx)
	if err != nil {
		t.Fatal(err)
	}
	project, err := a.Assignments.CreateProject(ctx, assignments.NewProject{Name: "long", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := a.Tasks.Create(ctx, tasks.NewTask{AssignmentID: project, Title: fmt.Sprint("long ", i), Objective: "o"}); err != nil {
			t.Fatal(err)
		}
	}
	go a.Runner.Serve(ctx, "test", 3, time.Second, quietLog())
	waitFor(t, 3*time.Second, func() bool {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ? AND status = 'running'`, project).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 3
	})
	claimed := func(id string) time.Duration {
		start := time.Now()
		waitFor(t, 2*time.Second, func() bool {
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM runs WHERE task_id = ?`, id).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == 1
		})
		return time.Since(start)
	}
	m, err := a.Chat.Post(ctx, chat.Post{ConversationID: conv, Text: "fast?", Channel: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if d := claimed(m.TurnTaskID); d > slack*100*time.Millisecond {
		t.Errorf("turn posted in this process claimed after %s, want within %s", d, slack*100*time.Millisecond)
	}
	waitFor(t, 2*time.Second, func() bool {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM conversation_messages WHERE author = 'agent'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	})
	other := &chat.Service{DB: a.DB, Tasks: a.Tasks, Assignments: a.Assignments, Runner: a.Runner, Now: time.Now}
	m, err = other.Post(ctx, chat.Post{ConversationID: conv, Text: "from another process", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	if d := claimed(m.TurnTaskID); d > slack*400*time.Millisecond {
		t.Errorf("turn written by another process claimed after %s, want within %s", d, slack*400*time.Millisecond)
	}
}

func waitFor(t *testing.T, limit time.Duration, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %s", limit)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestWindowIsCappedByBytesButKeepsTheQuestion(t *testing.T) {
	w := newWorld(t)
	w.app.Chat.WindowBytes = 1000
	for range 5 {
		w.say(strings.Repeat("long earlier message ", 20))
		w.drain()
	}
	first := strings.Repeat("the first half of a long question ", 40)
	question := strings.Repeat("the question itself is long too ", 40)
	w.say(first)
	w.say(question)
	w.drain()
	req := w.model.last()
	n := len(req.Messages)
	if n > 3+3 || req.Messages[n-1].Content != strings.TrimSpace(question) || req.Messages[n-2].Content != strings.TrimSpace(first) {
		t.Fatalf("request holds %d messages; want the byte cap to drop old ones but keep both messages being answered", n)
	}
}

func TestModelCommandShowsAndSetsTheConversationModel(t *testing.T) {
	w := newWorld(t)
	out := w.command("/model")
	if w.failed(out) || !strings.Contains(out.Text(), "automatic") || !strings.Contains(out.Text(), "cloud, default") {
		t.Fatalf("/model = %s", out.Text())
	}
	if r := w.command("/model nothing-like-this"); !w.failed(r) || !strings.Contains(r.Text(), "no such model") {
		t.Fatalf("/model unknown = %s", r.Text())
	}
	if r := w.command("/model cloud"); w.failed(r) {
		t.Fatal(r.Text())
	}
	var chosen string
	if err := w.app.DB.QueryRow(`SELECT COALESCE(model, '') FROM conversations WHERE id = ?`, w.conv).Scan(&chosen); err != nil {
		t.Fatal(err)
	}
	if chosen != "cloud" {
		t.Fatalf("conversation model = %q", chosen)
	}
	w.model.reply = func(llm.Request) (llm.Message, error) {
		return llm.Message{Content: "/model strong and /model tsk_x auto"}, nil
	}
	w.say("anything")
	w.drain()
	if err := w.app.DB.QueryRow(`SELECT COALESCE(model, '') FROM conversations WHERE id = ?`, w.conv).Scan(&chosen); err != nil {
		t.Fatal(err)
	}
	if chosen != "cloud" {
		t.Fatalf("a reply changed the conversation model to %q", chosen)
	}
}

func TestMCPCommandListsServersAndNeverAddsFromChat(t *testing.T) {
	w := newWorld(t)
	command := func(text string) string {
		w.say(text)
		results := w.by(chat.System, chat.KindCommandResult)
		return results[len(results)-1].Text()
	}
	out := command("/mcp")
	if !strings.Contains(out, "No MCP server is connected") || !strings.Contains(out, "agentd mcp add") {
		t.Fatalf("/mcp with no servers:\n%s", out)
	}
	if _, err := w.app.DB.Exec(`INSERT INTO mcp_servers (server, seen_at, state) VALUES ('chat', 0, 'ready'), ('old', 0, 'removed');
		INSERT INTO mcp_tools (server, tool, definition_hash, definition_json, status, first_seen_at, changed_at) VALUES
		('chat', 'read', 'a', '{}', 'accepted', 0, 0), ('chat', 'post', 'b', '{}', 'new', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	out = command("/mcp")
	if !strings.Contains(out, "chat") || !strings.Contains(out, "1 tool(s) accepted, 1 to review") || strings.Contains(out, "old") {
		t.Fatalf("/mcp:\n%s", out)
	}
	if out = command("/mcp add notes https://example.com/mcp"); !strings.Contains(out, "in a terminal") {
		t.Fatalf("/mcp add from a channel that cannot ask for secrets:\n%s", out)
	}
}

// A server's last error may echo its URL or a token; /mcp shows it scrubbed.
func TestMCPCommandScrubsAServersError(t *testing.T) {
	w := newWorld(t)
	if _, err := w.app.DB.Exec(`INSERT INTO mcp_servers (server, seen_at, state, last_error) VALUES ('files', 0, 'failed', ?)`,
		"connect https://u:SECRET1@mcp.example: 401 token=SECRET2"); err != nil {
		t.Fatal(err)
	}
	w.say("/mcp")
	results := w.by(chat.System, chat.KindCommandResult)
	if out := results[len(results)-1].Text(); strings.Contains(out, "SECRET") || !strings.Contains(out, "connect https://u:[redacted]@mcp.example") {
		t.Fatalf("/mcp = %q, want the server's error with its secrets redacted", out)
	}
}

// A database from before the rename keeps its chat assignment: the migration renames it
// instead of a second one being created.
func TestChatRenameMigrationKeepsTheAssignment(t *testing.T) {
	w := newWorld(t)
	db := w.app.DB
	if _, err := db.Exec(`UPDATE assignments SET builtin = 'front-desk', name = 'front-desk' WHERE id = ?`, w.chatAsg); err != nil {
		t.Fatal(err)
	}
	body, err := fs.ReadFile(migrations.FS, "021_chat_rename.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(body)); err != nil {
		t.Fatal(err)
	}
	again, err := w.app.Chat.ChatAssignment(w.ctx)
	if err != nil || again != w.chatAsg {
		t.Fatalf("ChatAssignment after the migration = %q, %v; want the same %q", again, err, w.chatAsg)
	}
	var name string
	var n int
	if err := db.QueryRow(`SELECT name FROM assignments WHERE id = ?`, w.chatAsg).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE builtin IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if name != "chat" || n != 1 {
		t.Fatalf("after the migration: name %q, %d built-in assignments; want chat, 1", name, n)
	}
}

// The three symptoms of a chat turn answered blind (#62) are pinned on the working path:
// the chat's own system prompt, the chat's read tools, and the owner's question last.
func TestChatBasicQuestionsReachTheModel(t *testing.T) {
	w := newWorld(t)
	for _, question := range []string{"What are you?", "How can I define responsibilities?"} {
		w.say(question)
		w.drain()
		req := w.model.last()
		if len(req.Messages) == 0 || req.Messages[len(req.Messages)-1].Role != llm.RoleUser ||
			req.Messages[len(req.Messages)-1].Content != question {
			t.Fatalf("latest question %q was not the final user message: %+v", question, req.Messages)
		}
		system := req.Messages[0]
		if system.Role != llm.RoleSystem || !strings.Contains(system.Content, "You are agentd, the owner's personal agent") ||
			strings.Contains(system.Content, "ongoing responsibility") {
			t.Fatalf("question %q was not opened with the chat prompt: %q", question, system.Content)
		}
		offered := false
		for _, d := range req.Tools {
			offered = offered || d.Name == "list_assignments"
		}
		if !offered {
			t.Fatalf("question %q was not offered the chat read tools: %+v", question, req.Tools)
		}
	}
	if replies := w.by(chat.Agent, chat.KindText); len(replies) != 2 {
		t.Fatalf("answered %d questions, want 2", len(replies))
	}
}

func TestChatTurnWithoutOwnerMessageCannotCallModel(t *testing.T) {
	w := newWorld(t)
	m := w.say("What are you?")
	// Simulate a corrupted/missing link between a stored owner message and
	// the turn. The runner must not send the generic task objective to an LLM.
	w.exec(`UPDATE conversation_messages SET turn_task_id = NULL WHERE id = ?`, m.ID)
	if _, err := w.app.Runner.RunOnceInteractive(w.ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	if n := w.model.count(); n != 0 {
		t.Fatalf("model invoked %d times without an owner message, want none", n)
	}
	var status, result string
	if err := w.app.DB.QueryRow(`SELECT status, COALESCE(result_json, '') FROM tasks WHERE assignment_id = ?`, w.chatAsg).Scan(&status, &result); err != nil {
		t.Fatal(err)
	}
	if status != tasks.Blocked || !strings.Contains(result, "has no owner message") {
		t.Fatalf("turn without an owner message = %s %s, want blocked at once", status, result)
	}
}

// A chat task titled like a turn but not made for an owner message (as a helper the chat
// model delegated may be) gets the ordinary opening: the guard keys on the origin code sets.
func TestDelegatedHelperTitledLikeATurnIsNotRefused(t *testing.T) {
	w := newWorld(t)
	id, err := w.app.Tasks.Create(w.ctx, tasks.NewTask{AssignmentID: w.chatAsg, OriginKey: "helper:x",
		Title: "Reply in conversation", Objective: "Check the inbox."})
	if err != nil {
		t.Fatal(err)
	}
	w.drainAll()
	if n := w.model.count(); n != 1 {
		t.Fatalf("model invoked %d times for the helper, want 1", n)
	}
	if last := w.model.last().Messages; last[len(last)-1].Content != "Check the inbox." {
		t.Fatalf("helper did not get the ordinary opening: %+v", last)
	}
	task, err := w.app.Tasks.Get(w.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != tasks.Completed {
		t.Fatalf("helper status = %s, want completed", task.Status)
	}
}

// A turn's reply lands after owner messages already queued for the next turn. The next
// turn's model view keeps every message from its first owner message on, so the earlier
// queued message is not cut off behind that reply by the byte budget.
func TestQueuedTurnKeepsOwnerMessagesAroundTheEarlierReply(t *testing.T) {
	w := newWorld(t)
	w.app.Chat.WindowBytes = 1 << 10
	big := strings.Repeat("long answer ", 350)
	first := true
	w.model.reply = func(llm.Request) (llm.Message, error) {
		if !first {
			return llm.Message{Content: "ok"}, nil
		}
		first = false
		if _, err := w.app.Chat.Post(w.ctx, chat.Post{ConversationID: w.conv, Text: "queued A", Channel: "cli"}); err != nil {
			return llm.Message{}, err
		}
		return llm.Message{Content: big}, nil
	}
	w.say("q1")
	w.work()
	w.say("queued B")
	w.drain()
	want := []string{"queued A", big, "queued B"}
	next := 0
	for _, m := range w.model.last().Messages {
		if next < len(want) && m.Content == want[next] {
			next++
		}
	}
	if next != len(want) {
		t.Fatalf("the second turn saw %d of queued A, the long reply and queued B in order; want all 3", next)
	}
}

func TestManyQueuedOwnerMessagesAreNotTruncatedFromChatTurn(t *testing.T) {
	w := newWorld(t)
	const count = 35 // More than the standard 30-message history window.
	for i := range count {
		w.say(fmt.Sprintf("queued question %d", i))
	}
	w.drain()
	seen := map[string]bool{}
	for _, msg := range w.model.last().Messages {
		if msg.Role == llm.RoleUser && strings.HasPrefix(msg.Content, "queued question ") {
			seen[msg.Content] = true
		}
	}
	for i := range count {
		question := fmt.Sprintf("queued question %d", i)
		if !seen[question] {
			t.Fatalf("owner message %q was lost from the turn's model request", question)
		}
	}
}

// Text stored before agentd scrubbed it (issues #90, #97), including the agent's replies, is
// scrubbed again whenever it is read; the owner's own words are shown as written.
func TestStoredChatTextIsScrubbedWhenRead(t *testing.T) {
	w := newWorld(t)
	w.exec(`INSERT INTO notifications (id, assignment_id, dedup_key, severity, title, body, status, created_at)
		VALUES ('ntf-old', ?, 'k', 'action', 'old', 'old', 'pending', 0)`, w.chatAsg)
	rows := []struct {
		author, kind, ref, body string
		hidden, kept            []string
	}{
		{chat.System, chat.KindCommandResult, "", `{"text":"Authorization: Bearer EXAMPLE1","sources":{"assignments":[]}}`,
			[]string{"EXAMPLE1"}, []string{`"sources"`}},
		{chat.System, chat.KindReport, "rpt-old", `{"title":"token=EXAMPLE2","text":"see https://u:EXAMPLE3@h.example"}`,
			[]string{"EXAMPLE2", "EXAMPLE3"}, nil},
		{chat.System, chat.KindNotification, "ntf-old", `{"title":"Task blocked: token=EXAMPLE4","text":"password=EXAMPLE5","severity":"action"}`,
			[]string{"EXAMPLE4", "EXAMPLE5"}, []string{`"severity":"action"`}},
		{chat.System, chat.KindError, "", `{"text":"failed: token=EXAMPLE6","failed":true}`,
			[]string{"EXAMPLE6"}, []string{`"failed":true`}},
		// The agent's replies are model text, so they are scrubbed too.
		{chat.Agent, chat.KindText, "", `{"text":"token=EXAMPLE7"}`, []string{"EXAMPLE7"}, nil},
		// Keys are matched in any case, as the cards decode them.
		{chat.System, chat.KindError, "", `{"Text":"token=EXAMPLE8","failed":true}`,
			[]string{"EXAMPLE8"}, []string{`"failed":true`}},
		{chat.System, chat.KindNotice, "", `{"text":"ok","TEXT":"password=EXAMPLE9"}`,
			[]string{"EXAMPLE9"}, []string{`"text":"ok"`}},
		// The owner's own words and the cards the owner decides on are kept byte for byte.
		{chat.Owner, chat.KindText, "", `{"text":"token=OWNER1"}`, nil, nil},
		{chat.System, chat.KindApproval, "", `{"n":1,"title":"send token=KEEP1","text":"token=KEEP1","arguments":{"body":"token=KEEP1"}}`, nil, nil},
		{chat.System, chat.KindProposal, "", `{"n":2,"title":"token=KEEP3","spec":"token=KEEP3"}`, nil, nil},
	}
	for i, r := range rows {
		w.exec(`INSERT INTO conversation_messages (id, conversation_id, seq, author, kind, body_json, ref_kind, ref_id, channel, created_at)
			VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), 'cli', 0)`,
			fmt.Sprint("old", i), w.conv, i+1, r.author, r.kind, r.body, r.kind, r.ref)
	}
	thread := w.thread()
	for i, r := range rows {
		got := string(thread[i].Body)
		if len(r.hidden) == 0 && got != r.body {
			t.Errorf("%s %s body = %s, want it as stored: %s", r.author, r.kind, got, r.body)
		}
		for _, h := range r.hidden {
			if strings.Contains(got, h) || !strings.Contains(got, "[redacted]") {
				t.Errorf("%s %s body = %s, want %s redacted", r.author, r.kind, got, h)
			}
		}
		for _, k := range r.kept {
			if !strings.Contains(got, k) {
				t.Errorf("%s %s body = %s, want it to keep %s", r.author, r.kind, got, k)
			}
		}
	}
	away, err := w.app.Chat.Away(w.ctx, w.conv, "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(away) != 2 {
		t.Fatalf("away holds %d cards, want the report and the notification", len(away))
	}
	for _, m := range away {
		if strings.Contains(string(m.Body), "EXAMPLE") || !strings.Contains(string(m.Body), "[redacted]") {
			t.Errorf("away card body = %s, want its secrets redacted", m.Body)
		}
	}
	w.say("what happened?")
	w.drain()
	var view strings.Builder
	for _, m := range w.model.last().Messages {
		view.WriteString(m.Content + "\n")
	}
	if strings.Contains(view.String(), "EXAMPLE") || !strings.Contains(view.String(), "token=OWNER1") {
		t.Fatalf("the model saw %q; want stored secrets redacted and the owner's words kept", view.String())
	}
	if n := w.count(`SELECT COUNT(*) FROM conversation_messages WHERE body_json LIKE '%EXAMPLE%'`); n != 7 {
		t.Fatalf("%d stored rows still hold their text, want the 7 left as stored", n)
	}
}

// A summary stored before agentd scrubbed it reaches neither a turn nor the next summary.
func TestStoredSummaryIsScrubbed(t *testing.T) {
	w := newWorld(t)
	w.exec(`UPDATE conversations SET summary_json = '{"text":"token=EXAMPLE3"}' WHERE id = ?`, w.conv)
	for i := 1; i <= 60; i++ {
		w.exec(`INSERT INTO conversation_messages (id, conversation_id, seq, author, kind, body_json, channel, created_at)
			VALUES (?, ?, ?, 'agent', 'text', json_object('text', ?), 'cli', 0)`, fmt.Sprint("old", i), w.conv, i, fmt.Sprint("message ", i))
	}
	var summaryReq *llm.Request
	w.model.reply = func(req llm.Request) (llm.Message, error) {
		if strings.HasPrefix(req.Messages[0].Content, "You keep a running summary") {
			summaryReq = &req
			return llm.Message{Content: "new summary"}, nil
		}
		return llm.Message{Content: "reply"}, nil
	}
	w.say("latest question")
	w.drain()
	var sawSummary bool
	for _, m := range w.model.last().Messages {
		if strings.Contains(m.Content, "EXAMPLE3") {
			t.Fatalf("the turn saw %q", m.Content)
		}
		sawSummary = sawSummary || strings.Contains(m.Content, "token=[redacted]")
	}
	if !sawSummary {
		t.Fatal("the turn did not see the stored summary, redacted")
	}
	w.drainAll()
	if summaryReq == nil {
		t.Fatal("no summary was asked for")
	}
	for _, m := range summaryReq.Messages {
		if strings.Contains(m.Content, "EXAMPLE3") {
			t.Fatalf("the summary task saw %q", m.Content)
		}
	}
}

func TestAnEmptyReplyLeavesANotice(t *testing.T) {
	w := newWorld(t)
	w.model.reply = func(llm.Request) (llm.Message, error) { return llm.Message{Content: " "}, nil }
	w.say("what is the BTC price?")
	w.drain()
	if replies := w.by(chat.Agent, chat.KindText); len(replies) != 0 {
		t.Fatalf("an empty reply was stored as a reply: %+v", replies)
	}
	notices := w.by(chat.System, chat.KindNotice)
	if len(notices) != 1 || !strings.Contains(notices[0].Text(), "without a reply") {
		t.Fatalf("notices = %+v", notices)
	}
	w.model.reply = nil
	w.say("hello?")
	w.drain()
	for _, m := range w.model.last().Messages {
		if m.Role == llm.RoleAssistant && strings.TrimSpace(m.Content) == "" && len(m.ToolCalls) == 0 {
			t.Fatalf("the next turn sent the model an empty assistant message: %+v", w.model.last().Messages)
		}
	}
}
