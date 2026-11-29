package chat_test

import (
	"encoding/json"
	"strings"
	"testing"

	"agentd/internal/chat"
	"agentd/internal/llm"
	"agentd/internal/policy"
	"agentd/internal/scheduler"
)

const strongTier = "; backup for the strong tier, in the cloud: its content goes to backup."

// tierWorld has a job that is not local-only and three tiers, each on its own model.
func tierWorld(t *testing.T) (*localWorld, string) {
	h := newLocalWorld(t, false)
	h.project_()
	h.app.Runner.Tiers = map[string]string{"fast": "local", "default": "cloud", "strong": "backup"}
	return h, h.project("refund", policy.Policy{})
}

// draftOn makes one draft on whichever model the turn runs on.
func (h *localWorld) draftOn(tool string, args map[string]any) {
	h.t.Helper()
	b, _ := json.Marshal(args)
	for _, p := range []*provider{h.model, h.local, h.backup} {
		h.set(p, func(req llm.Request) (llm.Message, error) {
			if req.Messages[len(req.Messages)-1].Role == llm.RoleTool {
				return llm.Message{Content: "Done."}, nil
			}
			return llm.Message{ToolCalls: []llm.ToolCall{{ID: "p1", Name: tool, Arguments: b}}}, nil
		})
	}
	h.say("add it")
	h.drain()
	h.project_()
}

// draftCard makes one draft and returns its card's text, or fails when no card was made.
func (h *localWorld) draftCard(tool string, args map[string]any) string {
	h.t.Helper()
	h.draftOn(tool, args)
	cards := h.by(chat.System, chat.KindProposal)
	if len(cards) != 1 {
		status, result := h.action(tool)
		h.t.Fatalf("proposal cards = %d, want one; the draft %s: %s", len(cards), status, result)
	}
	return cards[0].Card().Text
}

// taskTier is the tier of the one task the job has from a schedule or route.
func (h *localWorld) taskTier(job, origin string) string {
	h.t.Helper()
	var tier string
	if err := h.app.DB.QueryRow(`SELECT COALESCE(model_tier, '') FROM tasks WHERE assignment_id = ? AND origin_key LIKE ?`,
		job, origin+":%").Scan(&tier); err != nil {
		h.t.Fatalf("no task from a %s: %v", origin, err)
	}
	return tier
}

// A drafted schedule may ask for a tier. The card names the tier and the model it runs on,
// and once approved the schedule keeps it, so its tasks ask for it.
func TestDraftedScheduleKeepsItsTier(t *testing.T) {
	for _, tier := range []string{"strong", ""} {
		t.Run("tier "+tier, func(t *testing.T) {
			h, refund := tierWorld(t)
			schedule := map[string]any{"every": "24h", "title": "Daily", "objective": "Look again."}
			if tier != "" {
				schedule["tier"] = tier
			}
			text := h.draftCard("propose_schedule", map[string]any{"assignment_id": refund, "schedule": schedule})
			first, _, _ := strings.Cut(text, "\n")
			if named := strings.Contains(first, strongTier) && strings.Contains(text, "(asks for the strong tier)"); named != (tier != "") {
				t.Fatalf("card text:\n%s\nwant the strong tier and its model named: %v", text, tier != "")
			}
			h.approve("1")
			var stored string
			if err := h.app.DB.QueryRow(`SELECT COALESCE(tier, '') FROM schedules WHERE assignment_id = ?`, refund).Scan(&stored); err != nil || stored != tier {
				t.Fatalf("schedule tier = %q, %v; want %q, as the card said", stored, err, tier)
			}
			if _, err := h.app.Scheduler.FireSchedules(h.ctx); err != nil {
				t.Fatal(err)
			}
			if got := h.taskTier(refund, "schedule"); got != tier {
				t.Fatalf("the schedule's task asks for tier %q, want %q", got, tier)
			}
		})
	}
}

// The same for a drafted route: the card names its tier, and the tasks its events make ask for it.
func TestDraftedRouteKeepsItsTier(t *testing.T) {
	for _, tier := range []string{"strong", ""} {
		t.Run("tier "+tier, func(t *testing.T) {
			h, refund := tierWorld(t)
			route := map[string]any{"source": "bank", "kind": "transaction.posted", "title": "Posted", "objective": "Match it."}
			if tier != "" {
				route["tier"] = tier
			}
			text := h.draftCard("propose_route", map[string]any{"assignment_id": refund, "route": route})
			first, _, _ := strings.Cut(text, "\n")
			if named := strings.Contains(first, strongTier) && strings.Contains(text, "(asks for the strong tier)"); named != (tier != "") {
				t.Fatalf("card text:\n%s\nwant the strong tier and its model named: %v", text, tier != "")
			}
			h.approve("1")
			var stored string
			if err := h.app.DB.QueryRow(`SELECT COALESCE(tier, '') FROM event_routes WHERE assignment_id = ?`, refund).Scan(&stored); err != nil || stored != tier {
				t.Fatalf("route tier = %q, %v; want %q, as the card said", stored, err, tier)
			}
			if _, _, err := h.app.Scheduler.Ingest(h.ctx, scheduler.Event{Source: "bank", ExternalID: "t1", Kind: "transaction.posted",
				Payload: json.RawMessage(`{}`)}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.app.Scheduler.RouteEvents(h.ctx); err != nil {
				t.Fatal(err)
			}
			if got := h.taskTier(refund, "event"); got != tier {
				t.Fatalf("the route's task asks for tier %q, want %q", got, tier)
			}
		})
	}
}

// A tier that does not exist fails as a tool error, before the owner is asked.
func TestDraftWithAnUnknownTierReachesNoCard(t *testing.T) {
	for _, tc := range []struct {
		tool, part string
		fields     map[string]any
	}{
		{"propose_schedule", "schedule", map[string]any{"every": "24h", "title": "T", "objective": "O.", "tier": "huge"}},
		{"propose_route", "route", map[string]any{"source": "bank", "kind": "transaction.posted", "title": "T", "objective": "O.", "tier": "huge"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			h, refund := tierWorld(t)
			h.draftOn(tc.tool, map[string]any{"assignment_id": refund, tc.part: tc.fields})
			if status, result := h.action(tc.tool); status != "failed" || !strings.Contains(result, `tier \"huge\" is not one of fast, default, strong`) {
				t.Fatalf("action %s %s, want a tool error", status, result)
			}
			if cards := h.by(chat.System, chat.KindProposal); len(cards) != 0 {
				t.Fatalf("proposal cards = %+v, want none", cards)
			}
		})
	}
}
