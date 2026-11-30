package chat_test

import (
	"encoding/json"
	"strings"
	"testing"

	"agentd/internal/policy"
)

// The list of what waits names a draft by its card, so the owner knows which card to read
// before deciding; from the CLI, which has no cards, it says where the card is.
func TestApprovalsNamesTheCardOfAPolicyDraft(t *testing.T) {
	w := newCardWorld(t)
	clinic := w.project("clinic", budgetPolicy(false, 0.1))
	w.draftPolicy(clinic, budgetPolicy(false, 0.5))
	if r := w.command("/approvals"); w.failed(r) || !strings.Contains(r.Text(), `[1] approve? New policy for "clinic" (expires`) ||
		!strings.Contains(r.Text(), "/approve 1 or /reject 1") || strings.Contains(r.Text(), "propose_policy") {
		t.Fatalf("/approvals = %s, want the card's title and its number", r.Text())
	}
	cli, err := w.app.Chat.Command(w.ctx, "", "cli", "/approvals")
	if err != nil || !strings.Contains(cli, `approve? New policy for "clinic" (expires`) || !strings.Contains(cli, "its card is in agentd chat or the web app") {
		t.Fatalf("agentd approvals = %q, %v; want the card's title and where to read the card", cli, err)
	}
}

// An owner's edit applies at once, and the reply says what it changed with the marks a
// card shows: an edit without a models block takes local_only off.
func TestEditThatDropsTheModelsBlockSaysItWidens(t *testing.T) {
	w := newCardWorld(t)
	clinic := w.project("clinic", budgetPolicy(true, 0.1))
	w.draftPolicy(clinic, budgetPolicy(true, 0.5))
	b, _ := json.Marshal(map[string]any{"assignment_id": clinic, "policy": map[string]any{"tools": map[string]any{}, "limits": map[string]any{"max_llm_spend_usd": 0.1}}})
	r := w.command("/edit 1 " + string(b))
	if w.failed(r) || !strings.HasPrefix(r.Text(), "Applied your edited policy.\nWIDENS  ~ models: local only -> not local only\n") {
		t.Fatalf("/edit = %q, want the local_only line marked", r.Text())
	}
	if w.assignment(clinic).Policy.Models.LocalOnly {
		t.Fatal("the edit did not apply")
	}
}

// What an edit changed is a detail of the job it edits, so a cloud turn does not get the
// reply while that job is local-only.
func TestEditOfALocalOnlyJobsPolicyIsWithheld(t *testing.T) {
	h := newLocalWorld(t, true)
	h.project_()
	var clinic string
	if err := h.app.DB.QueryRow(`SELECT id FROM assignments WHERE name = 'clinic'`).Scan(&clinic); err != nil {
		t.Fatal(err)
	}
	edited := policy.Policy{Models: policy.ModelPolicy{LocalOnly: true}, Limits: policy.Limits{MaxLLMSpendUSD: 0.3}}
	h.draftPolicy(clinic, policy.Policy{Models: policy.ModelPolicy{LocalOnly: true}, Limits: policy.Limits{MaxLLMSpendUSD: 0.5}})
	b, _ := json.Marshal(map[string]any{"assignment_id": clinic, "policy": edited})
	if r := h.command("/edit 1 " + string(b)); h.failed(r) || !strings.Contains(r.Text(), "~ budget: no limit -> $0.30") {
		t.Fatalf("/edit = %q, want the budget line", r.Text())
	}
	_, turn := h.cloudTurn("what is new?")
	h.cloudNeverSaw()
	if c, r := line(turn, "/edit"), line(turn, "[system command_result"); !strings.HasPrefix(c, `/edit [details of "clinic" withheld`) ||
		!strings.HasPrefix(r, `[system command_result: details of "clinic" withheld`) {
		t.Fatalf("the cloud turn saw %q and %q, want the edit and its reply withheld for the clinic job", c, r)
	}
}
