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
