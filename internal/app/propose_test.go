package app_test

import (
	"encoding/json"
	"strings"
	"testing"

	"agentd/internal/assignments"
	"agentd/internal/policy"
	"agentd/internal/tools"
)

// A policy card says what the draft changes about where the job's data may go, and marks
// what widens it: local_only removed, or more models allowed.
func TestPolicyCardShowsModelLimitChanges(t *testing.T) {
	const (
		dropped  = "WIDENS  ~ models: local only -> not local only"
		explains = "          Its data may then go to a cloud model. If no other job is local only, conversations that stay on local models can move to a cloud model, with their earlier messages."
		noChange = "No change to tools, budget or model limits."
	)
	local := func(allowed ...string) policy.ModelPolicy {
		return policy.ModelPolicy{LocalOnly: true, Allowed: allowed}
	}
	open := func(allowed ...string) policy.ModelPolicy { return policy.ModelPolicy{Allowed: allowed} }
	cases := []struct {
		name          string
		before, after policy.ModelPolicy
		want          string
	}{
		{"local_only dropped", local(), open(), dropped + "\n" + explains},
		{"local_only added", open(), local(), "~ models: not local only -> local only"},
		{"allowed emptied", open("a"), open(), "WIDENS  ~ models allowed: a -> any configured model"},
		{"allowed grown", open("a"), open("a", "b"), "WIDENS  ~ models allowed: a -> a, b"},
		{"allowed shrunk", open("a", "b"), open("a"), "~ models allowed: a, b -> a"},
		{"allowed set", open(), open("a"), "~ models allowed: any configured model -> a"},
		{"allowed replaced", open("a"), open("b"), "WIDENS  ~ models allowed: a -> b"},
		{"both", local("a"), open("a", "b"), dropped + "\n" + explains + "\nWIDENS  ~ models allowed: a -> a, b"},
		{"identical", local("a"), local("a"), noChange},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			limits := policy.Limits{MaxLLMSpendUSD: 1}
			id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o",
				Policy: policy.Policy{Models: c.before, Limits: limits}})
			if err != nil {
				t.Fatal(err)
			}
			args, _ := json.Marshal(map[string]any{"assignment_id": id, "policy": policy.Policy{Models: c.after, Limits: limits}})
			_, text := a.Runner.Tools["propose_policy"].(tools.Describer).Describe(args)
			// The card's text is trimmed, so an unmarked first line loses its indent.
			if text != c.want {
				t.Errorf("card text:\n%s\nwant:\n%s", text, c.want)
			}
			if c.want != noChange && strings.Contains(text, "No change") {
				t.Errorf("card text says nothing changes:\n%s", text)
			}
		})
	}
}

// A card prints a draft's resources and model ids as written. One holding a line break
// could write lines of its own onto the card, so such a draft fails its check, which is
// before any card is made, for a new policy and for a new job alike.
func TestDraftWithALineBreakInAResourceOrModelIDIsRefused(t *testing.T) {
	const (
		badResource = "a resource cannot contain a line break or control character"
		badModel    = "a model id cannot contain a line break or control character"
	)
	rule := func(resources ...string) map[string]policy.Rule {
		return map[string]policy.Rule{"notify": {Mode: policy.RequireApproval, Resources: resources}}
	}
	cases := []struct {
		name   string
		tools  map[string]policy.Rule
		models []string
		want   string
	}{
		{"model id with a line break", nil, []string{"local\nWIDENS  ~ nothing: this line is made up"}, badModel},
		{"model id with a line separator", nil, []string{"local made up"}, badModel},
		{"resource with a line break", rule("a@example.com\n        ~ budget: made up"), nil, badResource},
		{"resource with a line separator", rule("a@example.com made up"), nil, badResource},
		{"resource with a paragraph separator", rule("a@example.com made up"), nil, badResource},
		{"resource with a carriage return", rule("ok", "a@example.com\rmade up"), nil, badResource},
		{"ordinary ids, addresses and paths", rule("a.b+c@example.com", "api.example.com", "/srv/data/my file.txt", "C123_ABC", "café"),
			[]string{"anthropic/claude-sonnet-4-5", "ollama/qwen2.5:14b", "local"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			limits := policy.Limits{MaxLLMSpendUSD: 1}
			id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o", Policy: policy.Policy{Limits: limits}})
			if err != nil {
				t.Fatal(err)
			}
			draft := policy.Policy{Tools: c.tools, Models: policy.ModelPolicy{Allowed: c.models}, Limits: limits}
			change, _ := json.Marshal(map[string]any{"assignment_id": id, "policy": draft})
			job, _ := json.Marshal(map[string]any{"spec": map[string]any{"kind": "project", "name": "new-job", "objective": "o", "policy": draft,
				"completion": map[string]any{"criteria": []any{map[string]any{"id": "done", "description": "Done"}}}}})
			for tool, args := range map[string]json.RawMessage{"propose_policy": change, "propose_assignment": job} {
				_, err := a.Runner.Tools[tool].Resource(args)
				switch {
				case c.want == "" && err != nil:
					t.Errorf("%s refused an ordinary draft: %v", tool, err)
				case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
					t.Errorf("%s check = %v, want it refused: %s", tool, err, c.want)
				}
			}
		})
	}
}
