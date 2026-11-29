package chat_test

import (
	"encoding/json"
	"strings"
	"testing"

	"agentd/internal/chat"
	"agentd/internal/llm"
	"agentd/internal/policy"
	"agentd/internal/tasks"
)

const (
	heldNote     = "it was written in a conversation that stays on local models"
	draftWarning = "Drafted in a conversation that stays on local models; its text may quote local-only work."
)

// onLocal puts the conversation on the local model and runs one turn there in which the
// model makes the calls and then replies. It returns what each call gave back.
func (h *localWorld) onLocal(text string, calls ...llm.ToolCall) []string {
	h.t.Helper()
	if r := h.command("/model local"); h.failed(r) {
		h.t.Fatal(r.Text())
	}
	for i := range calls {
		calls[i].ID = "call" + string(rune('0'+i))
	}
	var results []string
	h.set(h.local, func(req llm.Request) (llm.Message, error) {
		if req.Messages[len(req.Messages)-1].Role != llm.RoleTool {
			return llm.Message{ToolCalls: calls}, nil
		}
		for _, m := range req.Messages[len(req.Messages)-len(calls):] {
			results = append(results, m.Content)
		}
		return llm.Message{Content: "Done."}, nil
	})
	h.say(text)
	h.settle()
	h.set(h.local, h.quoting)
	if got := h.lastTurnModel(); got != "local" {
		h.t.Fatalf("the turn ran on %q, want local; errors = %+v", got, h.by(chat.System, chat.KindError))
	}
	return results
}

func (h *localWorld) statusReason(id string) string {
	h.t.Helper()
	var reason string
	if err := h.app.DB.QueryRow(`SELECT COALESCE(status_reason, '') FROM assignments WHERE id = ?`, id).Scan(&reason); err != nil {
		h.t.Fatal(err)
	}
	return reason
}

// A turn on a local model may have read local-only work, and what it writes through its
// tools is shown to cloud turns of other conversations: a pending draft, a pause reason.
func TestWhatAHeldTurnWritesIsWithheldFromCloudTurns(t *testing.T) {
	h := newLocalWorld(t, true)
	refund := h.project("refund", policy.Policy{})
	h.onLocal("pause it and draft the check",
		call("pause_assignment", map[string]string{"assignment_id": refund, "reason": "because of " + secret}),
		call("propose_task", map[string]string{"assignment_id": refund, "title": "Check " + secret, "objective": "Compare with " + secret}))
	if n := h.count(`SELECT COUNT(*) FROM approvals WHERE status = 'pending'`); n != 1 || h.assignment(refund).Status != "paused" {
		t.Fatalf("pending drafts = %d and the job is %s, want one draft and the job paused", n, h.assignment(refund).Status)
	}
	if got := h.statusReason(refund); got != "paused from chat" {
		t.Errorf("status reason = %q, want it without the reason a held turn wrote", got)
	}
	h.offCloud()
	h.startNew()
	got := h.ask("what is waiting?", call("list_waiting_on_owner", map[string]string{}), call("list_assignments", map[string]string{}),
		call("get_assignment", map[string]string{"id": refund}))
	h.cloudNeverSaw()
	if len(got) != 3 || !strings.Contains(got[0], `"kind":"approval"`) || !strings.Contains(got[0], heldNote) ||
		strings.Contains(got[0], "propose_task") || !strings.Contains(got[1], "paused from chat") || !strings.Contains(got[2], "paused from chat") {
		t.Fatalf("the cloud turn read %q; want the draft listed with its details withheld, and the pause without its reason", got)
	}
}

// The situation block tells every turn how the owner decided the chat's recent drafts,
// with each draft's resource: for a new job that is the name the model gave it.
func TestDecidedDraftOfAHeldTurnIsListedWithoutItsResource(t *testing.T) {
	h := newLocalWorld(t, true)
	h.project_()
	spec := refundSpec()
	spec["spec"].(map[string]any)["name"] = "ward-" + secret
	h.onLocal("draft it", call("propose_assignment", spec))
	h.project_()
	if r := h.command("/reject 1"); h.failed(r) {
		t.Fatal(r.Text())
	}
	h.settle()
	h.offCloud()
	h.startNew()
	_, turn := h.cloudTurn("what is new?")
	h.cloudNeverSaw()
	if s := line(turn, "Situation"); !strings.Contains(s, "- your propose_assignment was rejected by the owner") {
		t.Fatalf("the cloud turn's situation = %q, want the draft listed without its resource", s)
	}
	if r := h.command("/model local"); h.failed(r) {
		t.Fatal(r.Text())
	}
	before := len(turns(h.local))
	h.say("and now?")
	h.settle()
	if got := turns(h.local); len(got) != before+1 || !strings.Contains(line(got[before], "Situation"), "ward-"+secret) {
		t.Fatalf("local turns = %d, want one more whose situation names the draft", len(got)-before)
	}
	h.cloudNeverSaw()
}

// A pending approval's resource and an unknown-outcome action's tool and resource are
// details of the job, like the arguments.
func TestWaitingItemsOfLocalOnlyWorkAreWithheld(t *testing.T) {
	h := newLocalWorld(t, true)
	h.raise(true)
	waiting := call("list_waiting_on_owner", map[string]string{})
	got := h.ask("what is waiting?", waiting)
	h.exec(`UPDATE actions SET status = 'needs_reconciliation' WHERE tool_name = 'send'`)
	got = append(got, h.ask("and now?", waiting)...)
	h.cloudNeverSaw()
	if len(got) != 2 || !strings.Contains(got[0], `"kind":"approval"`) || !strings.Contains(got[1], `"kind":"unknown_outcome"`) ||
		strings.Contains(got[1], `"tool"`) || strings.Contains(got[1], `"resource"`) || strings.Count(got[1], "details withheld") < 4 {
		t.Fatalf("the cloud turn read %q; want the approval and the unknown outcome listed with their details withheld", got)
	}
	for _, p := range []*provider{h.model, h.local, h.backup} {
		h.set(p, h.quoting)
	}
	local := h.onLocal("what is waiting?", waiting)
	if len(local) != 1 || strings.Count(local[0], `"resource":"the clinic about `+secret) != 2 || strings.Contains(local[0], "withheld") {
		t.Fatalf("the local turn read %q; want the approval and the unknown outcome in full", local)
	}
	h.cloudNeverSaw()
}

// The card of a draft says where the work it creates will run, and a draft made by a turn
// on a local model says that its text may quote local-only work.
func TestDraftCardsSayWhereTheWorkRunsAndWhoDrafted(t *testing.T) {
	h := newLocalWorld(t, true)
	h.project_()
	refund := h.project("refund", policy.Policy{})
	drafts := []struct {
		tool string
		args map[string]any
	}{
		{"propose_task", map[string]any{"assignment_id": refund, "title": "Check", "objective": "Compare the totals."}},
		{"propose_schedule", map[string]any{"assignment_id": refund, "schedule": map[string]string{"every": "24h", "title": "Daily", "objective": "Look again."}}},
		{"propose_route", map[string]any{"assignment_id": refund, "route": map[string]string{"source": "bank", "kind": "transaction.posted", "title": "Posted", "objective": "Match it."}}},
	}
	for _, d := range drafts {
		h.propose("draft it", d.tool, d.args)
	}
	cards := h.by(chat.System, chat.KindProposal)
	if len(cards) != len(drafts) {
		t.Fatalf("proposal cards = %d, want %d; errors = %+v", len(cards), len(drafts), h.by(chat.System, chat.KindError))
	}
	for i, m := range cards {
		if text := m.Card().Text; !strings.Contains(text, "Model today: cloud, in the cloud: its content goes to cloud") || strings.Contains(text, draftWarning) {
			t.Errorf("%s card drafted by a cloud turn = %q, want where the work runs and no warning", drafts[i].tool, text)
		}
	}
	h.startNew()
	h.onLocal("draft it", call(drafts[0].tool, drafts[0].args))
	h.project_()
	cards = h.by(chat.System, chat.KindProposal)
	if len(cards) != 1 || !strings.Contains(cards[0].Card().Text, "Model today: cloud") || !strings.HasSuffix(cards[0].Card().Text, draftWarning) {
		t.Fatalf("proposal cards drafted by a local turn = %+v, want one that warns where its text may come from", cards)
	}
}

// The owner's own words go where the owner's turn sends them (invariant 27): a
// conversation that stays on local models can still forward one to work on a cloud model.
func TestHeldTurnCanForwardTheOwnersWordsToCloudWork(t *testing.T) {
	h := newLocalWorld(t, true)
	refund := h.project("refund", policy.Policy{})
	task, err := h.app.Tasks.Create(h.ctx, tasks.NewTask{AssignmentID: refund, Title: "Email the airline", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE tasks SET status = 'waiting_event' WHERE id = ?`, task)
	h.localTurn()
	var forward json.RawMessage
	h.set(h.local, func(req llm.Request) (llm.Message, error) {
		if req.Messages[len(req.Messages)-1].Role == llm.RoleTool {
			return llm.Message{Content: "Done."}, nil
		}
		return llm.Message{ToolCalls: []llm.ToolCall{{ID: "f1", Name: chat.ForwardTool, Arguments: forward}}}, nil
	})
	owner := h.say("tell the refund task to use booking XY123")
	forward, _ = json.Marshal(map[string]string{"message_id": owner.ID, "task_id": task})
	h.attempt()
	if held, err := h.app.Chat.LocalOnly(h.ctx, owner.TurnTaskID); err != nil || !held ||
		h.count(`SELECT COUNT(*) FROM owner_notes WHERE task_id = ? AND body = ?`, task, owner.Text()) != 1 {
		t.Fatalf("held = %v, %v, notes = %s; want the held turn's forward delivered word for word", held, err, h.dump(`SELECT task_id, body FROM owner_notes`))
	}
}

// Only a held turn loses its pause reason: a turn on a cloud model was shown no local-only
// work, and with no local-only job nothing is held.
func TestPauseReasonIsKeptUnlessTheTurnIsHeld(t *testing.T) {
	for _, tc := range []struct {
		name      string
		localOnly bool
	}{{"a cloud turn", true}, {"a local turn with no local-only job", false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalWorld(t, tc.localOnly)
			refund := h.project("refund", policy.Policy{})
			pause := call("pause_assignment", map[string]string{"assignment_id": refund, "reason": "the airline answered"})
			if tc.localOnly {
				h.ask("pause it", pause)
			} else {
				h.onLocal("pause it", pause)
			}
			if got := h.statusReason(refund); got != "paused from chat: the airline answered" {
				t.Fatalf("status reason = %q, want the reason kept", got)
			}
		})
	}
}
