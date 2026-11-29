package chat_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agentd/internal/chat"
	"agentd/internal/llm"
	"agentd/internal/policy"
	"agentd/internal/runner"
	"agentd/internal/tasks"
)

const (
	// secret is a detail of local-only work: text that must never reach a cloud model.
	secret       = "LOCALONLY-DIAGNOSIS-7"
	heldRefusal  = "so it stays on local models. Start a new conversation with /new and choose the model there."
	heldBlocked  = "This conversation stays on local models and none is available now. Bring the local model back, or start a new conversation with /new."
	summaryStart = "You keep a running summary"
)

// localWorld has the cloud model as the default, then a local model, then a second cloud
// model, and a project with the secret in the transcript of a finished task and in the
// title of a waiting one, which a turn's opening shows to a local model. Every model
// answers a turn by reading the finished task and quoting what it was given, and a summary
// request by quoting the messages it was given.
type localWorld struct {
	*world
	local  *provider
	backup *provider
	task   string
}

func newLocalWorld(t *testing.T, localOnly bool) *localWorld {
	t.Helper()
	h := &localWorld{world: newWorld(t), local: &provider{}, backup: &provider{}}
	h.app.Runner.Fallbacks = []runner.Candidate{{ID: "local", Provider: h.local, Local: true}, {ID: "backup", Provider: h.backup}}
	clinic := h.project("clinic", policy.Policy{Models: policy.ModelPolicy{LocalOnly: localOnly}})
	h.task = h.done(clinic, "local", llm.Message{Role: llm.RoleAssistant, Content: "The diagnosis is " + secret + "."})
	waiting, err := h.app.Tasks.Create(h.ctx, tasks.NewTask{AssignmentID: clinic, Title: "Wait for the results of " + secret, Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE tasks SET status = 'waiting_event' WHERE id = ?`, waiting)
	for _, p := range []*provider{h.model, h.local, h.backup} {
		h.set(p, h.quoting)
	}
	return h
}

func (h *localWorld) quoting(req llm.Request) (llm.Message, error) {
	last := req.Messages[len(req.Messages)-1]
	switch {
	case strings.HasPrefix(req.Messages[0].Content, summaryStart):
		return llm.Message{Content: "SUMMARY of: " + last.Content}, nil
	case last.Role == llm.RoleTool:
		return llm.Message{Content: "I read: " + last.Content}, nil
	}
	read := call("get_task", map[string]string{"id": h.task})
	return llm.Message{ToolCalls: []llm.ToolCall{read}}, nil
}

func (h *localWorld) set(p *provider, reply func(llm.Request) (llm.Message, error)) {
	p.mu.Lock()
	p.reply = reply
	p.mu.Unlock()
}

func down(llm.Request) (llm.Message, error) { return llm.Message{}, errors.New("overloaded") }

// during runs the event once, when the local model has written the call that reads the
// local-only task: the turn is open, and its next step holds what the task says.
func (h *localWorld) during(event func()) {
	done := false
	h.set(h.local, func(req llm.Request) (llm.Message, error) {
		m, err := h.quoting(req)
		if !done && len(m.ToolCalls) > 0 {
			done = true
			event()
		}
		return m, err
	})
}

// requests is every request a model received.
func requests(p *provider) []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.Request(nil), p.requests...)
}

func holds(req llm.Request, text string) bool {
	body, _ := json.Marshal(req.Messages)
	return strings.Contains(string(body), text)
}

// cloudNeverSaw fails the test if any request to a cloud model holds the secret.
func (h *localWorld) cloudNeverSaw() {
	h.t.Helper()
	for name, p := range map[string]*provider{"cloud": h.model, "backup": h.backup} {
		for _, req := range requests(p) {
			if holds(req, secret) {
				body, _ := json.Marshal(req.Messages)
				h.t.Fatalf("the secret reached the cloud model %s: %s", name, body)
			}
		}
	}
}

// offCloud fails the test if a cloud model was called at all.
func (h *localWorld) offCloud() {
	h.t.Helper()
	h.cloudNeverSaw()
	if n := h.model.count() + h.backup.count(); n != 0 {
		h.t.Fatalf("cloud models were called %d times, want none", n)
	}
}

// localTurn puts the conversation on the local model and runs one turn there, whose reply
// quotes the secret.
func (h *localWorld) localTurn() {
	h.t.Helper()
	if r := h.command("/model local"); h.failed(r) {
		h.t.Fatal(r.Text())
	}
	h.say("what is the diagnosis?")
	h.settle()
	h.offCloud()
	h.replied(1)
}

// replied checks how many replies the conversation holds, and that the last quotes the secret.
func (h *localWorld) replied(want int) {
	h.t.Helper()
	replies := h.by(chat.Agent, chat.KindText)
	if len(replies) != want || !strings.Contains(replies[len(replies)-1].Text(), secret) {
		h.t.Fatalf("replies = %+v, errors = %+v; want %d replies, the last one written by a local model that read the local-only task",
			replies, h.by(chat.System, chat.KindError), want)
	}
}

// blocked checks that the conversation's last error message says it stays on local models.
func (h *localWorld) blocked(want int) {
	h.t.Helper()
	errs := h.by(chat.System, chat.KindError)
	if len(errs) != want || errs[len(errs)-1].Text() != heldBlocked {
		h.t.Fatalf("errors = %+v, replies = %+v; want %d errors, the last saying the conversation stays on local models",
			errs, h.by(chat.Agent, chat.KindText), want)
	}
}

// refused checks that a /model command was refused because the conversation stays local,
// and that the conversation's stored choice is still want.
func (h *localWorld) refused(r chat.Message, want string) {
	h.t.Helper()
	if !h.failed(r) || !strings.Contains(r.Text(), heldRefusal) {
		h.t.Errorf("/model = %q (failed %v), want it refused because the conversation stays on local models", r.Text(), h.failed(r))
	}
	if got := h.choice(); got != want {
		h.t.Errorf("conversation model = %q after a refused choice, want it left as %q", got, want)
	}
}

func (h *localWorld) choice() string {
	h.t.Helper()
	var model string
	if err := h.app.DB.QueryRow(`SELECT COALESCE(model, '') FROM conversations WHERE id = ?`, h.conv).Scan(&model); err != nil {
		h.t.Fatal(err)
	}
	return model
}

// lastTurnModel is the model of the run of the conversation's latest started turn.
func (h *localWorld) lastTurnModel() string {
	h.t.Helper()
	var model string
	if err := h.app.DB.QueryRow(`SELECT model_id FROM runs WHERE task_id IN (SELECT turn_task_id FROM conversation_messages
		WHERE conversation_id = ?) ORDER BY rowid DESC LIMIT 1`, h.conv).Scan(&model); err != nil {
		h.t.Fatal(err)
	}
	return model
}

// exhaust runs every attempt of the ready tasks, failed ones too, past their backoff.
func (h *localWorld) exhaust() {
	h.t.Helper()
	for range 12 {
		_, _ = h.app.Runner.RunOnce(h.ctx, "worker") // attempts fail on purpose; tests check what is left
		h.clock.Advance(time.Hour)
	}
}

func (h *localWorld) allowOnly(models ...string) {
	h.t.Helper()
	p := chat.ChatPolicy()
	p.Models.Allowed = models
	if _, err := h.app.Assignments.SetPolicy(h.ctx, h.chatAsg, p, "owner"); err != nil {
		h.t.Fatal(err)
	}
}

// startNew starts a new conversation with /new and makes it the one the test talks in.
func (w *world) startNew() {
	w.t.Helper()
	if r := w.command("/new"); w.failed(r) {
		w.t.Fatal(r.Text())
	}
	if err := w.app.DB.QueryRow(`SELECT id FROM conversations ORDER BY rowid DESC LIMIT 1`).Scan(&w.conv); err != nil {
		w.t.Fatal(err)
	}
}

// answeredAfterNew checks the way out the owner is told about: a new conversation gets a
// reply, and nothing of the old one goes to a cloud model with it.
func (h *localWorld) answeredAfterNew() {
	h.t.Helper()
	h.startNew()
	h.say("hello again")
	h.settle()
	if replies := h.by(chat.Agent, chat.KindText); len(replies) != 1 {
		h.t.Fatalf("replies in the new conversation = %+v, errors = %+v; want one reply", replies, h.by(chat.System, chat.KindError))
	}
	h.cloudNeverSaw()
}

// A turn that opened on a local model may have read local-only work. Nothing moves it to
// a cloud model afterwards: it continues on a local model or is blocked.
func TestLocalTurnIsNeverMovedToACloudModel(t *testing.T) {
	t.Run("/model cloud while the turn is open", func(t *testing.T) {
		h := newLocalWorld(t, true)
		if r := h.command("/model local"); h.failed(r) {
			t.Fatal(r.Text())
		}
		var r chat.Message
		h.during(func() { r = h.command("/model cloud") })
		h.say("what is the diagnosis?")
		h.settle()
		h.offCloud()
		h.refused(r, "local")
		h.replied(1)
		h.answeredAfterNew()
	})

	t.Run("chat policy edited", func(t *testing.T) {
		h := newLocalWorld(t, true)
		if r := h.command("/model local"); h.failed(r) {
			t.Fatal(r.Text())
		}
		h.during(func() { h.allowOnly("cloud") })
		h.say("what is the diagnosis?")
		h.settle()
		h.offCloud()
		h.blocked(1)
		// The blocked turn does not hold up the conversation: the next message is answered
		// once a local model is allowed again.
		h.allowOnly()
		h.say("and now?")
		h.settle()
		h.offCloud()
		h.replied(1)
		h.answeredAfterNew()
	})

	// A turn moves to the next model after an error only before the first reply in what it
	// was shown, so this is a conversation's first turn. Its opening was built for a local
	// model: it names what the local-only project waits for.
	for _, tc := range []struct {
		name   string
		second bool
	}{{"local model fails", false}, {"local model fails with a second local model configured", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalWorld(t, true)
			other := &provider{reply: h.quoting}
			if tc.second {
				h.app.Runner.Fallbacks = append(h.app.Runner.Fallbacks, runner.Candidate{ID: "local2", Provider: other, Local: true})
			}
			if r := h.command("/model local"); h.failed(r) {
				t.Fatal(r.Text())
			}
			h.set(h.local, down)
			h.say("what is the diagnosis?")
			h.exhaust()
			if got := requests(h.local); len(got) == 0 || !holds(got[0], secret) {
				t.Fatalf("local requests = %d, want the failed one to hold what local-only work waits for", len(got))
			}
			h.offCloud()
			if !tc.second {
				if errs := h.by(chat.System, chat.KindError); len(errs) != 1 || !strings.Contains(errs[0].Text(), "could not reach the model") {
					t.Fatalf("errors = %+v, want one saying the model could not be reached", errs)
				}
			} else {
				h.replied(1)
				if n, model := other.count(), h.lastTurnModel(); n != 2 || model != "local2" {
					t.Fatalf("the second local model was called %d times and the turn ended on %q, want the turn answered there", n, model)
				}
			}
			h.answeredAfterNew()
		})
	}

	// The turn's tier is fast, mapped to the local model; a failed attempt moves the task
	// to the default tier, mapped to the cloud model.
	t.Run("escalation after a failed attempt", func(t *testing.T) {
		h := newLocalWorld(t, true)
		h.app.Runner.Tiers = map[string]string{"fast": "local", "default": "cloud"}
		h.set(h.local, func(req llm.Request) (llm.Message, error) {
			if req.Messages[len(req.Messages)-1].Role == llm.RoleTool {
				return down(req)
			}
			return h.quoting(req)
		})
		h.say("what is the diagnosis?")
		h.exhaust()
		var tier string
		if err := h.app.DB.QueryRow(`SELECT model_tier FROM tasks WHERE id = (SELECT turn_task_id FROM conversation_messages
			WHERE conversation_id = ? AND author = 'owner' LIMIT 1)`, h.conv).Scan(&tier); err != nil {
			t.Fatal(err)
		}
		h.offCloud()
		last := requests(h.local)
		if tier == "fast" || len(last) < 3 || !holds(last[len(last)-1], secret) {
			t.Fatalf("tier = %q after %d local calls; want the turn escalated after reading the local-only task and failing", tier, len(last))
		}
		if errs := h.by(chat.System, chat.KindError); len(errs) != 1 || !strings.Contains(errs[0].Text(), "could not reach the model") {
			t.Fatalf("errors = %+v, want one saying the model could not be reached", errs)
		}
		h.set(h.local, h.quoting)
		h.answeredAfterNew()
	})

	t.Run("restart with the model removed", func(t *testing.T) {
		h := newLocalWorld(t, true)
		if r := h.command("/model local"); h.failed(r) {
			t.Fatal(r.Text())
		}
		all := h.app.Runner.Fallbacks
		h.during(func() { h.app.Runner.Fallbacks = all[1:] })
		h.say("what is the diagnosis?")
		h.settle()
		h.offCloud()
		h.blocked(1)
		// The conversation is not stuck: the next message makes a turn, blocked before it
		// opens while no local model is configured and answered when one is back.
		h.say("and now?")
		h.settle()
		h.offCloud()
		h.blocked(2)
		h.app.Runner.Fallbacks = all
		h.say("and now?")
		h.settle()
		h.offCloud()
		h.replied(1)
		h.answeredAfterNew()
	})
}

// A conversation in which a turn ran on a local model holds what that turn wrote and what
// the owner then wrote. Its later turns and its summary run only on local models.
func TestConversationThatRanLocalStaysLocal(t *testing.T) {
	question := "is " + secret + " serious?"

	t.Run("/model cloud is refused", func(t *testing.T) {
		h := newLocalWorld(t, true)
		h.localTurn()
		h.refused(h.command("/model cloud"), "local")
		h.refused(h.command("/model backup"), "local")
		h.say(question)
		h.settle()
		h.offCloud()
		h.replied(2)
		if r := h.command("/model local"); h.failed(r) {
			t.Fatalf("/model local = %s, want a local choice accepted", r.Text())
		}
	})

	t.Run("automatic choice that resolves to the cloud model", func(t *testing.T) {
		h := newLocalWorld(t, true)
		h.localTurn()
		if r := h.command("/model auto"); h.failed(r) || h.choice() != "" {
			t.Fatalf("/model auto = %s with choice %q, want it accepted", r.Text(), h.choice())
		}
		h.say(question)
		h.settle()
		h.offCloud()
		h.replied(2)
		if got := h.lastTurnModel(); got != "local" {
			t.Fatalf("the turn ran on %q, want local", got)
		}
	})

	t.Run("a cloud choice already stored", func(t *testing.T) {
		h := newLocalWorld(t, true)
		h.localTurn()
		h.exec(`UPDATE conversations SET model = 'cloud' WHERE id = ?`, h.conv)
		h.say(question)
		h.settle()
		h.offCloud()
		h.replied(2)
		if got := h.lastTurnModel(); got != "local" {
			t.Fatalf("the turn ran on %q, want local", got)
		}
		r := h.command("/model")
		if h.failed(r) || !strings.Contains(r.Text(), "It stays on local models") || !strings.Contains(r.Text(), "Your choice of cloud is not used") ||
			!strings.Contains(r.Text(), "/new") {
			t.Fatalf("/model = %s, want it to say the conversation stays on local models and the stored choice is not used", r.Text())
		}
	})

	t.Run("the chat policy allows only the cloud model", func(t *testing.T) {
		h := newLocalWorld(t, true)
		h.localTurn()
		h.allowOnly("cloud")
		h.say(question)
		h.settle()
		h.offCloud()
		h.blocked(1)
		if n := h.count(`SELECT COUNT(*) FROM runs WHERE task_id IN (SELECT turn_task_id FROM conversation_messages WHERE conversation_id = ?)`, h.conv); n != 1 {
			t.Fatalf("the conversation has %d runs, want the blocked turn to have opened none", n)
		}
		h.allowOnly()
		h.say("and now?")
		h.settle()
		h.offCloud()
		h.replied(2)
		h.answeredAfterNew()
	})

	t.Run("the earlier turn's model is no longer configured", func(t *testing.T) {
		h := newLocalWorld(t, true)
		h.localTurn()
		other := &provider{reply: h.quoting}
		h.app.Runner.Fallbacks = []runner.Candidate{{ID: "backup", Provider: h.backup}, {ID: "local2", Provider: other, Local: true}}
		h.refused(h.command("/model cloud"), "local")
		h.say(question)
		h.settle()
		h.offCloud()
		h.replied(2)
		if n, model := other.count(), h.lastTurnModel(); n != 2 || model != "local2" {
			t.Fatalf("the other local model was called %d times and the turn ran on %q, want the turn answered there", n, model)
		}
	})

	// A fallback or a re-pin changes a run's model and keeps the model it was resolved to.
	// A local turn moved to a cloud model that way, before the hold existed, still holds
	// the conversation.
	t.Run("the earlier turn's run was moved to the cloud model", func(t *testing.T) {
		h := newLocalWorld(t, true)
		h.localTurn()
		h.exec(`UPDATE runs SET model_id = 'cloud' WHERE task_id IN (SELECT turn_task_id FROM conversation_messages WHERE conversation_id = ?)`, h.conv)
		if n := h.count(`SELECT COUNT(*) FROM runs WHERE model_id = 'cloud' AND requested_model = 'local'`); n != 1 {
			t.Fatalf("%d runs are on cloud and were resolved to local, want the earlier turn's one", n)
		}
		h.refused(h.command("/model cloud"), "local")
		if r := h.command("/model auto"); h.failed(r) || h.choice() != "" {
			t.Fatalf("/model auto = %s with choice %q, want it accepted", r.Text(), h.choice())
		}
		h.say(question)
		h.settle()
		h.offCloud()
		h.replied(2)
		if got := h.lastTurnModel(); got != "local" {
			t.Fatalf("the turn ran on %q, want local", got)
		}
	})

	for _, tc := range []struct {
		name   string
		local  bool
		status string
	}{{"the summary runs on a local model", true, tasks.Completed}, {"the summary is blocked when no local model is configured", false, tasks.Blocked}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalWorld(t, true)
			h.localTurn()
			summary := h.queueSummary(question)
			if !tc.local {
				h.app.Runner.Fallbacks = h.app.Runner.Fallbacks[1:]
			}
			h.settle()
			h.offCloud()
			if got, _ := h.app.Tasks.Get(h.ctx, summary); got.Status != tc.status {
				t.Fatalf("summary task = %s %s, want %s", got.Status, got.Result, tc.status)
			}
			if got := h.summaryRequests(); (got == 1) != tc.local {
				t.Fatalf("the local model got %d summary requests holding the conversation", got)
			}
			if n := h.count(`SELECT COUNT(*) FROM conversations WHERE id = ? AND summary_task_id IS NULL
				AND (COALESCE(json_extract(summary_json, '$.text'), '') LIKE 'SUMMARY of:%') = ?`, h.conv, tc.local); n != 1 {
				t.Fatal("the conversation's summary was not left as the summary task's end should leave it")
			}
		})
	}
}

// queueSummary runs one more local turn with a window so small that its end queues a
// summary task over the earlier messages, and returns that task without running it.
func (h *localWorld) queueSummary(text string) string {
	h.t.Helper()
	h.app.Chat.Window, h.app.Chat.SummarizeBatch = 1, 1
	h.say(text)
	h.attempt()
	h.offCloud()
	h.replied(2)
	var id string
	if err := h.app.DB.QueryRow(`SELECT summary_task_id FROM conversations WHERE id = ? AND summary_task_id IS NOT NULL`, h.conv).Scan(&id); err != nil {
		h.t.Fatalf("no summary task was queued: %v", err)
	}
	return id
}

// summaryRequests counts the summary requests the local model got that hold the secret.
func (h *localWorld) summaryRequests() int {
	n := 0
	for _, req := range requests(h.local) {
		if strings.HasPrefix(req.Messages[0].Content, summaryStart) && holds(req, secret) {
			n++
		}
	}
	return n
}

// The summary task has no tier and is not a turn, so the conversation's own choice of
// model does not reach it: without the hold it runs on the default model, a cloud one.
func TestSummaryOfALocalConversationStaysLocal(t *testing.T) {
	h := newLocalWorld(t, true)
	h.localTurn()
	summary := h.queueSummary("is " + secret + " serious?")
	h.settle()
	h.offCloud()
	var model string
	if err := h.app.DB.QueryRow(`SELECT model_id FROM runs WHERE task_id = ?`, summary).Scan(&model); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.app.Tasks.Get(h.ctx, summary); got.Status != tasks.Completed || model != "local" || h.summaryRequests() != 1 {
		t.Fatalf("summary task = %s on %q with %d local summary requests, want it completed on local", got.Status, model, h.summaryRequests())
	}
}

// A summary task that ends blocked is unlinked from its conversation. Retried, it is still
// held on local models, by the model of its own run.
func TestRetriedSummaryTaskStaysLocal(t *testing.T) {
	h := newLocalWorld(t, true)
	h.localTurn()
	summary := h.queueSummary("is " + secret + " serious?")
	h.set(h.local, down)
	h.exhaust()
	h.offCloud()
	if got, _ := h.app.Tasks.Get(h.ctx, summary); got.Status != tasks.Blocked ||
		h.count(`SELECT COUNT(*) FROM conversations WHERE summary_task_id IS NOT NULL`) != 0 {
		t.Fatalf("summary task = %s %s, want it blocked and unlinked from its conversation", got.Status, got.Result)
	}
	for _, reply := range []func(llm.Request) (llm.Message, error){down, h.quoting} {
		h.set(h.local, reply)
		if err := h.app.Runner.Retry(h.ctx, summary, "owner", ""); err != nil {
			t.Fatal(err)
		}
		h.exhaust()
		h.offCloud()
	}
	var model string
	if err := h.app.DB.QueryRow(`SELECT model_id FROM runs WHERE task_id = ?`, summary).Scan(&model); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.app.Tasks.Get(h.ctx, summary); got.Status != tasks.Completed || model != "local" {
		t.Fatalf("summary task = %s on %q, want it completed on local once the local model is back", got.Status, model)
	}
}

// The hold follows a started turn's own run: a turn on the cloud model that waits for the
// owner's decision finishes there, though a later turn made the conversation local.
func TestCloudTurnWaitingOnACardIsNotMoved(t *testing.T) {
	h := newLocalWorld(t, true)
	h.project_()
	h.propose("draft the refund", "propose_assignment", refundSpec())
	var waiting, model string
	if err := h.app.DB.QueryRow(`SELECT t.id, r.model_id FROM tasks t JOIN runs r ON r.task_id = t.id WHERE t.status = 'waiting_approval'`).
		Scan(&waiting, &model); err != nil || model != "cloud" {
		t.Fatalf("turn waiting on its card: on %q, %v; want one on cloud", model, err)
	}
	h.set(h.model, h.quoting)
	if r := h.command("/model local"); h.failed(r) {
		t.Fatal(r.Text())
	}
	h.say("what is the diagnosis?")
	h.settle()
	h.replied(1)
	if r := h.command("/model auto"); h.failed(r) {
		t.Fatal(r.Text())
	}
	h.refused(h.command("/model cloud"), "")

	before := h.model.count()
	h.set(h.model, func(req llm.Request) (llm.Message, error) { return llm.Message{Content: "Drafted."}, nil })
	if r := h.command("/approve 1"); h.failed(r) {
		t.Fatal(r.Text())
	}
	h.drain()
	var status string
	if err := h.app.DB.QueryRow(`SELECT t.status, r.model_id FROM tasks t JOIN runs r ON r.task_id = t.id WHERE t.id = ?`, waiting).
		Scan(&status, &model); err != nil {
		t.Fatal(err)
	}
	switched := h.count(`SELECT COUNT(*) FROM audit_log WHERE operation = 'run.model_switched' AND object_id IN (SELECT id FROM runs WHERE task_id = ?)`, waiting)
	if status != tasks.Completed || model != "cloud" || switched != 0 || h.model.count() != before+1 {
		t.Fatalf("the waiting turn = %s on %q after %d switches and %d more cloud calls; want it finished on cloud", status, model, switched, h.model.count()-before)
	}
	h.cloudNeverSaw()

	h.set(h.model, h.quoting)
	before = h.model.count()
	h.say("is " + secret + " serious?")
	h.drain()
	h.cloudNeverSaw()
	if got := h.lastTurnModel(); got != "local" || h.model.count() != before {
		t.Fatalf("the next turn ran on %q with %d cloud calls, want it on local", got, h.model.count()-before)
	}
}

// A turn resolved to the cloud model that fell back to the local one ran there, and may
// have read local-only work: the conversation is held like any other that ran local.
func TestCloudTurnThatFellBackToLocalHoldsTheConversation(t *testing.T) {
	h := newLocalWorld(t, true)
	h.set(h.model, down)
	h.say("what is the diagnosis?")
	h.settle()
	h.replied(1)
	if n, model := h.model.count(), h.lastTurnModel(); n != 1 || model != "local" {
		t.Fatalf("cloud calls = %d and the turn ended on %q, want one failed cloud call and a fallback to local", n, model)
	}
	h.set(h.model, h.quoting)
	h.refused(h.command("/model cloud"), "")
	h.say("is " + secret + " serious?")
	h.settle()
	h.cloudNeverSaw()
	if n, model := h.model.count()+h.backup.count(), h.lastTurnModel(); n != 1 || model != "local" {
		t.Fatalf("cloud calls = %d and the turn ran on %q, want no further cloud call", n, model)
	}
	h.replied(2)
}

// With no local-only assignment there is nothing to keep on this machine, and the chat
// chooses, moves and falls back between local and cloud models as before.
func TestWithoutLocalOnlyWorkNothingChanges(t *testing.T) {
	h := newLocalWorld(t, false)
	h.localTurn()
	r := h.command("/model")
	if h.failed(r) || strings.Contains(r.Text(), "stays on local models") {
		t.Fatalf("/model = %s, want no word of a hold", r.Text())
	}
	if r := h.command("/model cloud"); h.failed(r) || h.choice() != "cloud" {
		t.Fatalf("/model cloud = %s with choice %q, want it accepted", r.Text(), h.choice())
	}
	h.say("and what does it mean?")
	h.settle()
	if n, model := h.model.count(), h.lastTurnModel(); n != 2 || model != "cloud" || !holds(requests(h.model)[0], "I read: ") || !holds(requests(h.model)[0], secret) {
		t.Fatalf("cloud calls = %d on %q, want the turn on cloud with the conversation's earlier messages", n, model)
	}

	// A conversation's first turn on the local model moves to the next model, a cloud one,
	// when the local model fails.
	h.startNew()
	if r := h.command("/model local"); h.failed(r) {
		t.Fatal(r.Text())
	}
	h.set(h.local, down)
	h.say("and now?")
	h.settle()
	got := requests(h.backup)
	if model := h.lastTurnModel(); len(got) != 2 || model != "backup" || !holds(got[0], secret) {
		t.Fatalf("calls to the next model = %d and the turn ended on %q, want a fallback from local to the cloud model after it", len(got), model)
	}
	if replies := h.by(chat.Agent, chat.KindText); len(replies) != 1 {
		t.Fatalf("replies = %d, want the turn answered", len(replies))
	}
}

// A conversation that only ever ran on a cloud model is not held: its turns and summary
// run on the cloud model, local-only work is withheld from them, and /model works.
func TestCloudConversationWithLocalOnlyWorkIsUnchanged(t *testing.T) {
	h := newLocalWorld(t, true)
	h.say("what is the diagnosis?")
	h.settle()
	h.app.Chat.Window, h.app.Chat.SummarizeBatch = 1, 1
	h.say("and what does it mean?")
	h.settle()
	replies := h.by(chat.Agent, chat.KindText)
	if len(replies) != 2 || !strings.Contains(replies[0].Text(), "details withheld") || h.local.count() != 0 {
		t.Fatalf("replies = %+v with %d local calls; want two cloud turns told that the local-only task is withheld", replies, h.local.count())
	}
	summaries := 0
	for _, req := range requests(h.model) {
		if strings.HasPrefix(req.Messages[0].Content, summaryStart) {
			summaries++
		}
	}
	if summaries != 1 || h.count(`SELECT COUNT(*) FROM conversations WHERE id = ? AND json_extract(summary_json, '$.text') LIKE 'SUMMARY of:%'`, h.conv) != 1 {
		t.Fatalf("summary requests to the cloud model = %d, want the summary written there", summaries)
	}
	h.cloudNeverSaw()
	r := h.command("/model")
	if h.failed(r) || strings.Contains(r.Text(), "stays on local models") {
		t.Fatalf("/model = %s, want no word of a hold", r.Text())
	}
	for _, choice := range []string{"cloud", "backup", "local", "auto"} {
		if r := h.command("/model " + choice); h.failed(r) {
			t.Fatalf("/model %s = %s, want it accepted", choice, r.Text())
		}
	}
}

// A draft that takes local_only off a job ends the hold when it is the last such job. The
// card the owner decides on says so, before anything is approved.
func TestPolicyDraftThatDropsLocalOnlyShowsItOnTheCard(t *testing.T) {
	h := newLocalWorld(t, true)
	h.localTurn()
	h.startNew()
	h.project_()
	var clinic string
	if err := h.app.DB.QueryRow(`SELECT assignment_id FROM tasks WHERE id = ?`, h.task).Scan(&clinic); err != nil {
		t.Fatal(err)
	}
	h.propose("raise the clinic's budget", "propose_policy", map[string]any{"assignment_id": clinic,
		"policy": map[string]any{"tools": map[string]any{}, "limits": map[string]any{"max_llm_spend_usd": 0.5}}})
	cards := h.by(chat.System, chat.KindProposal)
	if len(cards) != 1 || cards[0].Status != "pending" {
		t.Fatalf("proposal cards = %+v, errors = %+v; want one pending card", cards, h.by(chat.System, chat.KindError))
	}
	text := cards[0].Card().Text
	for _, want := range []string{"WIDENS  ~ models: local only -> not local only",
		"conversations that stay on local models can move to a cloud model"} {
		if !strings.Contains(text, want) {
			t.Errorf("card text = %q, want it to hold %q", text, want)
		}
	}
	a, err := h.app.Assignments.Get(h.ctx, clinic)
	if err != nil || !a.Policy.Models.LocalOnly {
		t.Fatalf("clinic local-only = %v, %v; want it unchanged before the owner decides", a.Policy.Models.LocalOnly, err)
	}
}

// allowInChat adds one tool to the chat's default policy, as an owner can.
func (h *localWorld) allowInChat(tool string) {
	h.t.Helper()
	p := chat.ChatPolicy()
	p.Tools[tool] = policy.Rule{Mode: policy.Allow}
	if _, err := h.app.Assignments.SetPolicy(h.ctx, h.chatAsg, p, "owner"); err != nil {
		h.t.Fatal(err)
	}
}

// starting makes every model answer a turn by reading the local-only task, then starting
// a task with one tool call, then replying; a started task replies at once.
func (h *localWorld) starting(start llm.ToolCall) {
	for _, p := range []*provider{h.model, h.local, h.backup} {
		h.set(p, func(req llm.Request) (llm.Message, error) {
			results := 0
			for _, m := range req.Messages {
				if m.Role == llm.RoleTool {
					results++
				}
			}
			switch {
			case opensWith(req, handover):
				return llm.Message{Content: "Helper done."}, nil
			case results == 0:
				return llm.Message{ToolCalls: []llm.ToolCall{call("get_task", map[string]string{"id": h.task})}}, nil
			case results == 1:
				return llm.Message{ToolCalls: []llm.ToolCall{start}}, nil
			}
			return llm.Message{Content: "Started."}, nil
		})
	}
}

// handover is text a turn gives to a task it starts.
const handover = "HANDOVER of " + secret

// opensWith reports whether a request's opening, not a tool call the model wrote, holds the text.
func opensWith(req llm.Request, text string) bool {
	for _, m := range req.Messages {
		if (m.Role == llm.RoleSystem || m.Role == llm.RoleUser) && strings.Contains(m.Content, text) {
			return true
		}
	}
	return false
}

// startedOn is the models of the runs of tasks that a task started, joined by commas.
func (h *localWorld) startedOn() string {
	h.t.Helper()
	var models string
	if err := h.app.DB.QueryRow(`SELECT COALESCE(GROUP_CONCAT(r.model_id), '') FROM runs r JOIN tasks t ON t.id = r.task_id
		WHERE t.parent_task_id IS NOT NULL`).Scan(&models); err != nil {
		h.t.Fatal(err)
	}
	return models
}

var starters = []struct {
	tool string
	call llm.ToolCall
}{
	{"delegate", call("delegate", map[string]any{"title": "Check", "objective": handover, "allowed_tools": []string{"list_assignments"}})},
	{"schedule_followup", call("schedule_followup", map[string]any{"after_hours": 0.5, "reason": handover})},
}

// A helper or a follow-up opens with text the turn that started it wrote. When that turn
// ran on a local model it may be local-only work, so the started task runs only on local
// models too.
func TestTaskStartedByAHeldTurnStaysLocal(t *testing.T) {
	for _, c := range starters {
		t.Run(c.tool, func(t *testing.T) {
			h := newLocalWorld(t, true)
			h.allowInChat(c.tool)
			h.starting(c.call)
			if r := h.command("/model local"); h.failed(r) {
				t.Fatal(r.Text())
			}
			h.say("what is the diagnosis?")
			h.settle()
			h.clock.Advance(time.Hour)
			h.settle()
			if got := h.startedOn(); got != "local" {
				t.Errorf("runs of the started task = %q, want one on local", got)
			}
			opened := false
			for _, req := range requests(h.local) {
				opened = opened || opensWith(req, handover)
			}
			if !opened {
				t.Errorf("no request to the local model opens with the text the turn handed over; tasks: %s",
					h.dump(`SELECT id, status, COALESCE(parent_task_id, '') FROM tasks`))
			}
			h.offCloud()
		})
	}
}

// A started task whose starter has no run cannot be judged by the model the starter ran
// on, so it is held as if the starter had run on a local model.
func TestTaskStartedByATaskWithNoRunStaysLocal(t *testing.T) {
	h := newLocalWorld(t, true)
	starter, err := h.app.Tasks.Create(h.ctx, tasks.NewTask{AssignmentID: h.chatAsg, Title: "Starter", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	started, err := h.app.Tasks.Create(h.ctx, tasks.NewTask{AssignmentID: h.chatAsg, ParentTaskID: starter, Title: "Check", Objective: handover})
	if err != nil {
		t.Fatal(err)
	}
	if n := h.count(`SELECT COUNT(*) FROM runs WHERE task_id IN (?, ?)`, starter, started); n != 0 {
		t.Fatalf("runs of the two tasks = %d, want none", n)
	}
	if local, err := h.app.Chat.LocalOnly(h.ctx, started); err != nil || !local {
		t.Fatalf("LocalOnly of a task started by a task with no run = %v, %v; want it held", local, err)
	}
	if local, err := h.app.Chat.LocalOnly(h.ctx, starter); err != nil || local {
		t.Fatalf("LocalOnly of a task that no task started = %v, %v; want it not held", local, err)
	}
}

// A turn on a cloud model was not shown local-only work, so the helper it starts runs on
// the cloud model as before.
func TestHelperOfACloudTurnRunsOnCloud(t *testing.T) {
	h := newLocalWorld(t, true)
	h.allowInChat("delegate")
	h.starting(starters[0].call)
	h.say("what is the diagnosis?")
	h.settle()
	if got := h.startedOn(); got != "cloud" || h.local.count() != 0 {
		t.Fatalf("runs of the helper = %q with %d local calls, want it on cloud", got, h.local.count())
	}
	opened := false
	for _, req := range requests(h.model) {
		opened = opened || opensWith(req, handover)
	}
	if !opened {
		t.Fatal("no request to the cloud model opens with the text the turn handed over")
	}
}
