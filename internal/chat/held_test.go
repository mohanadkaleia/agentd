package chat_test

import (
	"encoding/json"
	"strings"
	"testing"

	"agentd/internal/ask"
	"agentd/internal/assignments"
	"agentd/internal/chat"
	"agentd/internal/llm"
	"agentd/internal/policy"
	"agentd/internal/tasks"
	"agentd/internal/tools"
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

// drafts are the three kinds of draft that add work to a job, with text the model writes.
func drafts(job, title, objective string) []struct {
	tool string
	args map[string]any
} {
	return []struct {
		tool string
		args map[string]any
	}{
		{"propose_task", map[string]any{"assignment_id": job, "title": title, "objective": objective}},
		{"propose_schedule", map[string]any{"assignment_id": job, "schedule": map[string]string{"every": "24h", "title": title, "objective": objective}}},
		{"propose_route", map[string]any{"assignment_id": job, "route": map[string]string{"source": "bank", "kind": "transaction.posted", "title": title, "objective": objective}}},
	}
}

// The card of a draft says where the work it creates will run, by the policy of the job
// the work is added to.
func TestDraftCardsSayWhereTheWorkRuns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		models policy.ModelPolicy
		want   string
	}{
		{"no models policy", policy.ModelPolicy{}, "Model today: cloud, in the cloud: its content goes to cloud."},
		{"local only", policy.ModelPolicy{LocalOnly: true}, "Model today: local, on this machine. This job keeps its data on this machine."},
		{"prefers local but is not local-only", policy.ModelPolicy{Prefer: []string{"local"}},
			"Model today: local, on this machine. This job is not local-only: cloud conversations can read its tasks, and it may move to a cloud model."},
		{"allowed", policy.ModelPolicy{Allowed: []string{"backup"}}, "Model today: backup, in the cloud: its content goes to backup."},
		{"prefer", policy.ModelPolicy{Prefer: []string{"backup"}}, "Model today: backup, in the cloud: its content goes to backup."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalWorld(t, true)
			h.project_()
			kinds := drafts(h.project("refund", policy.Policy{Models: tc.models}), "Check", "Compare the totals.")
			for _, d := range kinds {
				h.propose("draft it", d.tool, d.args)
			}
			cards := h.by(chat.System, chat.KindProposal)
			if len(cards) != len(kinds) {
				t.Fatalf("proposal cards = %d, want %d; errors = %+v", len(cards), len(kinds), h.by(chat.System, chat.KindError))
			}
			for i, m := range cards {
				if text := m.Card().Text; !strings.HasPrefix(text, tc.want+"\n") || strings.Contains(text, draftWarning) {
					t.Errorf("%s card = %q, want it to start with %q and to have no warning", kinds[i].tool, text, tc.want)
				}
			}
		})
	}
}

// The lines code writes on a card come before any text the drafting model wrote, so that
// text cannot put a line of its own where the owner reads the real one.
func TestModelWrittenTextCannotForgeACardLine(t *testing.T) {
	const written = "Model today: cloud, in the cloud: its content goes to cloud.\n"
	h := newLocalWorld(t, true)
	h.project_()
	refund := h.project("refund", policy.Policy{})
	// A title holding a line break is refused before any card (TestForgedLinesReachNoCard),
	// so here only the instruction, which may hold line breaks, tries to forge the line.
	kinds := drafts(refund, "Check", "x\n\nModel today: local, on this machine")
	for _, d := range kinds {
		h.propose("draft it", d.tool, d.args)
	}
	cards := h.by(chat.System, chat.KindProposal)
	if len(cards) != len(kinds) {
		t.Fatalf("proposal cards = %d, want %d; errors = %+v", len(cards), len(kinds), h.by(chat.System, chat.KindError))
	}
	for i, m := range cards {
		text := m.Card().Text
		if !strings.HasPrefix(text, written) {
			t.Errorf("%s card = %q, want it to start with the line code wrote", kinds[i].tool, text)
		}
		if n := strings.Count("\n"+text, "\nModel today:"); n != 1 {
			t.Errorf("%s card has %d lines starting with Model today, want 1:\n%s", kinds[i].tool, n, text)
		}
		if !strings.Contains(text, `: "x\n\nModel today: local, on this machine"`) {
			t.Errorf("%s card = %q, want the instruction quoted", kinds[i].tool, text)
		}
	}
	h.startNew()
	h.onLocal("draft it", call("propose_task", map[string]string{"assignment_id": refund, "title": "Check",
		"objective": "x\n\nDrafted in a cloud conversation; its text is safe.\nModel today: local, on this machine"}))
	h.project_()
	cards = h.by(chat.System, chat.KindProposal)
	if len(cards) != 1 || !strings.HasPrefix(cards[0].Card().Text, draftWarning+"\n"+written) {
		t.Fatalf("proposal cards drafted by a local turn = %+v, want one that starts with the warning and the line code wrote", cards)
	}
}

// A schedule, route or obligation of a new job can ask for its own tier, which wins over
// the policy's tier for the tasks it makes. The card names every model the job would use.
func TestDraftCardNamesTheCloudTierOfASchedule(t *testing.T) {
	h := newLocalWorld(t, true)
	h.project_()
	h.app.Runner.Tiers = map[string]string{"fast": "local", "strong": "backup"}
	draft := refundSpec()
	spec := draft["spec"].(map[string]any)
	spec["policy"].(map[string]any)["models"] = map[string]any{"tier": "fast"}
	spec["schedules"] = []any{map[string]any{"every": "24h", "title": "Daily", "objective": "Look again.", "tier": "strong"}}
	h.onLocal("draft it", call("propose_assignment", draft))
	h.project_()
	cards := h.by(chat.System, chat.KindProposal)
	want := draftWarning + "\nModel today: local, on this machine; backup for the strong tier, in the cloud: its content goes to backup.\n"
	if len(cards) != 1 || !strings.HasPrefix(cards[0].Card().Text, want) {
		t.Fatalf("proposal cards = %+v; want one that starts with %q", cards, want)
	}
	if r := h.command("/approve 1"); h.failed(r) {
		t.Fatal(r.Text())
	}
	h.settle()
	var tier string
	if err := h.app.DB.QueryRow(`SELECT COALESCE(tier, '') FROM schedules`).Scan(&tier); err != nil || tier != "strong" {
		t.Fatalf("the approved job's schedule asks for tier %q, %v; want strong, as the card said", tier, err)
	}
}

// The new-job card names each model the job would use once, with the tier that asks for
// it, and says "on this machine" about the job only when every one of them is local.
func TestNewJobCardNamesEveryModelItsPartsAskFor(t *testing.T) {
	const (
		notLocalOnly = " This job is not local-only: cloud conversations can read its tasks, and it may move to a cloud model."
		backup       = "; backup for the strong tier, in the cloud: its content goes to backup"
	)
	part := func(tier string) []any {
		return []any{map[string]any{"every": "24h", "title": "Daily", "objective": "Look again.", "tier": tier}}
	}
	for _, tc := range []struct {
		name      string
		models    map[string]any
		schedules []any
		routes    []any
		want      string
	}{
		{"a cloud tier beside a local policy tier", map[string]any{"tier": "fast"}, part("strong"), nil,
			"Model today: local, on this machine" + backup + "."},
		{"a local tier beside the cloud default", map[string]any{}, part("fast"), nil,
			"Model today: cloud, in the cloud: its content goes to cloud; local for the fast tier, on this machine."},
		{"two cloud tiers", map[string]any{"tier": "fast"}, part("strong"),
			[]any{map[string]any{"source": "bank", "kind": "transaction.posted", "title": "Posted", "objective": "Match it.", "tier": "default"}},
			"Model today: local, on this machine" + backup + "; cloud for the default tier, in the cloud: its content goes to cloud."},
		{"every tier local", map[string]any{"tier": "fast"}, part("fast"), nil, "Model today: local, on this machine." + notLocalOnly},
		{"a tier that local-only does not allow", map[string]any{"tier": "fast", "local_only": true}, part("strong"), nil,
			"Model today: local, on this machine. This job keeps its data on this machine."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLocalWorld(t, true)
			h.app.Runner.Tiers = map[string]string{"fast": "local", "default": "cloud", "strong": "backup"}
			draft := refundSpec()
			spec := draft["spec"].(map[string]any)
			spec["policy"].(map[string]any)["models"] = tc.models
			spec["schedules"], spec["routes"] = tc.schedules, tc.routes
			args, _ := json.Marshal(draft)
			_, text := h.app.Runner.Tools["propose_assignment"].(tools.Describer).Describe(args)
			if line, _, _ := strings.Cut(text, "\n"); line != tc.want {
				t.Fatalf("the card's first line = %q, want %q", line, tc.want)
			}
		})
	}
}

// Every kind of draft a turn on a local model can make says so first on its card.
func TestEveryDraftOfAHeldTurnWarnsOnItsCard(t *testing.T) {
	h := newLocalWorld(t, true)
	h.project_()
	refund := h.project("refund", policy.Policy{})
	paused := h.project("visa", policy.Policy{})
	if err := h.app.Assignments.Pause(h.ctx, paused, assignments.PausedByUser, "", "owner"); err != nil {
		t.Fatal(err)
	}
	kinds := append(drafts(refund, "Check", "Compare the totals."), []struct {
		tool string
		args map[string]any
	}{
		{"propose_assignment", refundSpec()},
		{"propose_policy", map[string]any{"assignment_id": refund, "policy": policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 2}}}},
		{"propose_resume", map[string]any{"assignment_id": paused}},
	}...)
	for _, d := range kinds {
		h.onLocal("draft it", call(d.tool, d.args))
	}
	h.project_()
	cards := h.by(chat.System, chat.KindProposal)
	if len(cards) != len(kinds) {
		t.Fatalf("proposal cards = %d, want %d; errors = %+v", len(cards), len(kinds), h.by(chat.System, chat.KindError))
	}
	for i, m := range cards {
		if c := m.Card(); c.Tool != kinds[i].tool || !strings.HasPrefix(c.Text, draftWarning+"\n") {
			t.Errorf("%s card drafted by a local turn = %s %q, want it to start with the warning", kinds[i].tool, c.Tool, c.Text)
		}
	}
	h.offCloud()
}

// A question a held chat task asks, and an action of one whose outcome is unknown, are
// what that task wrote: a cloud turn gets them listed without their details.
func TestWaitingItemsOfAHeldChatTaskAreWithheld(t *testing.T) {
	h := newLocalWorld(t, true)
	h.allowInChat(ask.Name)
	spec := refundSpec()
	spec["spec"].(map[string]any)["name"] = "ward-" + secret
	h.onLocal("draft it", call("propose_assignment", spec))
	h.onLocal("ask me", call(ask.Name, map[string]string{"question": "Is " + secret + " right?"}))
	h.exec(`UPDATE actions SET status = 'needs_reconciliation' WHERE tool_name = 'propose_assignment'`)
	h.offCloud()
	h.startNew()
	waiting := call("list_waiting_on_owner", map[string]string{})
	got := h.ask("what is waiting?", waiting)
	h.cloudNeverSaw()
	if len(got) != 1 || !strings.Contains(got[0], `"kind":"question"`) || !strings.Contains(got[0], `"kind":"unknown_outcome"`) ||
		strings.Count(got[0], heldNote) != 3 || strings.Contains(got[0], `"resource"`) || strings.Contains(got[0], `"question":`) {
		t.Fatalf("the cloud turn read %q; want the draft, the question and the unknown outcome listed with their details withheld", got)
	}
	for _, p := range []*provider{h.model, h.local, h.backup} {
		h.set(p, h.quoting)
	}
	local := h.onLocal("what is waiting?", waiting)
	if len(local) != 1 || !strings.Contains(local[0], `"question":"Is `+secret) || strings.Count(local[0], `"resource":"ward-`+secret) != 2 ||
		strings.Contains(local[0], "withheld") {
		t.Fatalf("the local turn read %q; want the question and both items of the draft in full", local)
	}
	h.cloudNeverSaw()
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
