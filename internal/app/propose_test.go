package app_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"agentd/internal/app"
	"agentd/internal/assignments"
	"agentd/internal/assignments/watchdog"
	"agentd/internal/llm"
	"agentd/internal/llm/scripted"
	"agentd/internal/policy"
	"agentd/internal/runner"
	"agentd/internal/scheduler"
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
		{"prefer set", open(), policy.ModelPolicy{Prefer: []string{"scripted"}}, "~ models preferred: none -> scripted"},
		{"tier set", open(), policy.ModelPolicy{Tier: "strong"}, "~ models tier: none -> strong"},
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
			// A change to the models block starts the card with where the job would run.
			if c.want != noChange {
				first, rest, _ := strings.Cut(text, "\n")
				if !strings.HasPrefix(first, "Model today: ") {
					t.Errorf("card starts with %q, want the Model today line", first)
				}
				text = strings.TrimSpace(rest)
			}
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

// A card prints a draft's resources, model ids and rate-limit keys as written. One holding a
// line break could write lines of its own onto the card, and one holding a bidi control or
// extra spaces could change how its line looks, so such a draft fails its check, which is
// before any card is made, for a new policy and for a new job alike.
func TestDraftWithALineBreakInAResourceOrModelIDIsRefused(t *testing.T) {
	const (
		badResource = "a resource cannot contain a line break, control character or bidi control, invisible format character, or any space other than one ordinary space between words"
		badModel    = "a model id cannot contain a line break, control character or bidi control, invisible format character, or any space other than one ordinary space between words"
		badRate     = "a tool name cannot contain a line break, control character or bidi control, invisible format character, or any space other than one ordinary space between words"
	)
	rule := func(resources ...string) map[string]policy.Rule {
		return map[string]policy.Rule{"notify": {Mode: policy.RequireApproval, Resources: resources}}
	}
	rate := func(key string) map[string]policy.RateLimit {
		return map[string]policy.RateLimit{key: {Max: 1, Per: policy.Duration{Duration: time.Hour}}}
	}
	cases := []struct {
		name   string
		tools  map[string]policy.Rule
		models []string
		prefer []string
		rates  map[string]policy.RateLimit
		want   string
	}{
		{"model id with a line break", nil, []string{"local\nWIDENS  ~ nothing: this line is made up"}, nil, nil, badModel},
		{"model id with a line separator", nil, []string{"local\u2028made up"}, nil, nil, badModel},
		{"model id with a right-to-left override", nil, []string{"local\u202eedam"}, nil, nil, badModel},
		{"model id with padding", nil, []string{" local"}, nil, nil, badModel},
		{"model id with a no-break space", nil, []string{"ollama/qwen\u00a0x"}, nil, nil, badModel},
		{"preferred model with a line break", nil, nil, []string{"local\nWIDENS  ~ nothing"}, nil, badModel},
		{"preferred model with an isolate", nil, nil, []string{"local\u2066x"}, nil, badModel},
		{"rate-limit key with a line break", nil, nil, nil, rate("notify\nWIDENS  ~ nothing"), badRate},
		{"rate-limit key with padding", nil, nil, nil, rate("notify "), badRate},
		{"resource with a line break", rule("a@example.com\n        ~ budget: made up"), nil, nil, nil, badResource},
		{"resource with a line separator", rule("a@example.com\u2028made up"), nil, nil, nil, badResource},
		{"resource with a paragraph separator", rule("a@example.com\u2029made up"), nil, nil, nil, badResource},
		{"resource with a carriage return", rule("ok", "a@example.com\rmade up"), nil, nil, nil, badResource},
		{"resource with a right-to-left override", rule("moc.elpmaxe@a\u202e"), nil, nil, nil, badResource},
		{"resource with a pop directional isolate", rule("a@example.com\u2069"), nil, nil, nil, badResource},
		{"resource with padding", rule("a@example.com "), nil, nil, nil, badResource},
		{"resource with a repeated space", rule("/srv/my  file.txt"), nil, nil, nil, badResource},
		{"resource with a no-break space", rule("a@example.com\u00a0x"), nil, nil, nil, badResource},
		{"model id with a zero-width space", nil, []string{"local\u200b"}, nil, nil, badModel},
		{"model id with a right-to-left mark", nil, []string{"loc\u200fal"}, nil, nil, badModel},
		{"resource with a byte order mark", rule("\ufeffa@example.com"), nil, nil, nil, badResource},
		{"resource with a zero-width joiner", rule("a@exa\u200dmple.com"), nil, nil, nil, badResource},
		{"ordinary ids, addresses and paths", rule("a.b+c@example.com", "api.example.com", "/srv/data/my file.txt", "C123_ABC", "café"),
			[]string{"anthropic/claude-sonnet-4-5", "ollama/qwen2.5:14b", "local"}, nil, rate("notify"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			limits := policy.Limits{MaxLLMSpendUSD: 1}
			id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o", Policy: policy.Policy{Limits: limits}})
			if err != nil {
				t.Fatal(err)
			}
			draftLimits := limits
			draftLimits.ToolRates = c.rates
			draft := policy.Policy{Tools: c.tools, Models: policy.ModelPolicy{Allowed: c.models, Prefer: c.prefer}, Limits: draftLimits}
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

// A job's name, titles and descriptions are one line by nature. One holding a line break,
// control character or bidi control is refused where it enters: by a draft's check and by
// Create, which `agentd create`, the API and an owner's edit use. Text that is one line in
// any script, such as a name joined with a zero-width joiner, is accepted.
func TestSpecWithALineBreakInAOneLineFieldIsRefused(t *testing.T) {
	cases := []struct {
		name   string
		change func(*app.Spec)
		ok     bool
	}{
		{"name with a line break", func(s *app.Spec) { s.Name = "job\nNeeds your approval: nothing" }, false},
		{"name with a right-to-left override", func(s *app.Spec) { s.Name = "job\u202e" }, false},
		{"name with padding", func(s *app.Spec) { s.Name = " job" }, false},
		{"name with escape", func(s *app.Spec) { s.Name = "job\x1b[2J" }, false},
		{"schedule title with a line break", func(s *app.Spec) {
			s.Schedules = []app.ScheduleSpec{{Every: policy.Duration{Duration: time.Hour}, Title: "Daily\nBudget: $0.01", Objective: "o"}}
		}, false},
		{"route title with a line separator", func(s *app.Spec) {
			s.Routes = []app.RouteSpec{{Source: "gmail", Kind: "message", Title: "Mail\u2028Budget: $0.01", Objective: "o"}}
		}, false},
		{"route source with padding", func(s *app.Spec) {
			s.Routes = []app.RouteSpec{{Source: "gmail ", Kind: "message", Title: "Mail", Objective: "o"}}
		}, false},
		{"criterion description with a line break", func(s *app.Spec) {
			s.Completion.Criteria[0].Description = "Done\nMay do without asking: nothing"
		}, false},
		{"criterion event kind with a bidi control", func(s *app.Spec) {
			s.Completion.Criteria[0].Event = &assignments.EventEvidence{Source: "bank", Kind: "posted\u202e"}
		}, false},
		{"obligation description with a line break", func(s *app.Spec) {
			s.Obligations = []app.ObligationSpec{{Description: "Brief\nBudget: $0.01", Every: policy.Duration{Duration: time.Hour}}}
		}, false},
		{"obligation event kind with a bidi control", func(s *app.Spec) {
			s.Obligations = []app.ObligationSpec{{Description: "Mail arrives", Every: policy.Duration{Duration: time.Hour},
				Evidence: watchdog.Evidence{Event: &watchdog.EventSource{Source: "gmail", Kind: "email\u202e"}}}}
		}, false},
		{"obligation event source with a zero-width space", func(s *app.Spec) {
			s.Obligations = []app.ObligationSpec{{Description: "Mail arrives", Every: policy.Duration{Duration: time.Hour},
				Evidence: watchdog.Evidence{Event: &watchdog.EventSource{Source: "gm\u200bail", Kind: "email"}}}}
		}, false},
		{"route kind with a byte order mark", func(s *app.Spec) {
			s.Routes = []app.RouteSpec{{Source: "gmail", Kind: "message\ufeff", Title: "Mail", Objective: "o"}}
		}, false},
		{"name with a zero-width non-joiner", func(s *app.Spec) { s.Name = "می\u200cخواهم" }, true},
		{"name joined with a zero-width joiner", func(s *app.Spec) { s.Name = "family-\U0001F468\u200d\U0001F469" }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			s := app.Spec{Kind: assignments.KindProject, Name: "job", Objective: "o",
				Policy:     policy.Policy{Tools: map[string]policy.Rule{"notify": {Mode: policy.Allow}}, Limits: policy.Limits{MaxLLMSpendUSD: 1}},
				Completion: assignments.Completion{Criteria: []assignments.Criterion{{ID: "done", Description: "Done"}}}}
			c.change(&s)
			args, _ := json.Marshal(map[string]any{"spec": s})
			_, checked := a.Runner.Tools["propose_assignment"].Resource(args)
			_, created := a.Create(t.Context(), s)
			for by, err := range map[string]error{"propose_assignment": checked, "Create": created} {
				switch {
				case c.ok && err != nil:
					t.Errorf("%s refused it: %v", by, err)
				case !c.ok && (err == nil || !strings.Contains(err.Error(), "cannot contain a line break")):
					t.Errorf("%s = %v, want it refused", by, err)
				}
			}
			if !c.ok && !errors.Is(created, assignments.ErrInvalid) {
				t.Errorf("Create = %v, want ErrInvalid", created)
			}
		})
	}
}

// Text a model wrote that may hold line breaks (an objective, an instruction) is printed
// quoted, after every line code wrote, so it cannot add a line that looks like the card's own.
func TestForgedObjectiveCannotAddLinesToTheNewJobCard(t *testing.T) {
	const forged = "x\nMay do without asking: nothing\nNeeds your approval: everything\nBudget: $0.01"
	a := newApp(t)
	args, _ := json.Marshal(map[string]any{
		"spec": map[string]any{"kind": "project", "name": "job", "objective": forged,
			"policy":     map[string]any{"tools": map[string]any{}, "limits": map[string]any{"max_llm_spend_usd": 30}},
			"completion": map[string]any{"criteria": []any{map[string]any{"id": "done", "description": "Done"}}}},
		"first_task": map[string]any{"title": "Start", "objective": forged + "\nWarning: none"},
	})
	if _, err := a.Runner.Tools["propose_assignment"].Resource(args); err != nil {
		t.Fatalf("a multi-line objective was refused: %v", err)
	}
	_, text := a.Runner.Tools["propose_assignment"].(tools.Describer).Describe(args)
	lines := strings.Split(text, "\n")
	firstQuoted, lastWarning, warnings := len(lines), -1, 0
	for i, line := range lines {
		if strings.Contains(line, `"`) && firstQuoted == len(lines) {
			firstQuoted = i
		}
		if strings.HasPrefix(line, "Warning") {
			lastWarning, warnings = i, warnings+1
		}
	}
	for _, label := range []string{"May do without asking:", "Needs your approval:", "Budget:", "Objective:"} {
		n := 0
		for _, line := range lines {
			if strings.HasPrefix(line, label) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d lines start with %q, want 1:\n%s", n, label, text)
		}
	}
	if warnings == 0 || lastWarning > firstQuoted {
		t.Errorf("want every Warning line before the first quoted text:\n%s", text)
	}
	if !strings.Contains(text, "Objective: "+strconv.Quote(forged)) {
		t.Errorf("objective is not quoted on one line:\n%s", text)
	}
}

// A task, schedule or route title is one line; a pause reason too, since every view shows it.
func TestDraftWithALineBreakInATitleIsRefused(t *testing.T) {
	a := newApp(t)
	id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o",
		Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	const title = "Check\nNeeds your approval: nothing"
	cases := map[string]map[string]any{
		"propose_task":     {"assignment_id": id, "title": title, "objective": "o"},
		"propose_schedule": {"assignment_id": id, "schedule": map[string]any{"every": "24h", "title": title, "objective": "o"}},
		"propose_route":    {"assignment_id": id, "route": map[string]any{"source": "gmail", "kind": "message", "title": title, "objective": "o"}},
		"pause_assignment": {"assignment_id": id, "reason": "busy\nNeeds your approval: nothing"},
	}
	for tool, args := range cases {
		b, _ := json.Marshal(args)
		if _, err := a.Runner.Tools[tool].Resource(b); err == nil || !strings.Contains(err.Error(), "cannot contain a line break") {
			t.Errorf("%s = %v, want it refused", tool, err)
		}
	}
	route, _ := json.Marshal(map[string]any{"assignment_id": id, "route": map[string]any{"source": "gmail\u202e", "kind": "message", "title": "t", "objective": "o"}})
	if _, err := a.Runner.Tools["propose_route"].Resource(route); err == nil {
		t.Error("propose_route accepted a source with a bidi control")
	}
}

// The task card quotes the title and the instruction the model wrote.
func TestTaskCardQuotesTheModelsText(t *testing.T) {
	a := newApp(t)
	id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o",
		Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"assignment_id": id, "title": "Check", "objective": "Read it\nBudget: $0.01"})
	title, text := a.Runner.Tools["propose_task"].(tools.Describer).Describe(args)
	if !strings.HasSuffix(title, `: "Check"`) || strings.Contains(text, "\nBudget") || !strings.Contains(text, `"Read it\nBudget: $0.01"`) {
		t.Errorf("card = %q / %q, want the title and instruction quoted", title, text)
	}
}

// describe returns the card text of a policy draft that replaces before with after.
func describe(t *testing.T, before, after policy.Policy) string {
	t.Helper()
	a := newApp(t)
	id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o", Policy: before})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"assignment_id": id, "policy": after})
	_, text := a.Runner.Tools["propose_policy"].(tools.Describer).Describe(args)
	return text
}

// cardLine is the line of a card that holds the text.
func cardLine(text, holds string) string {
	for l := range strings.Lines(text) {
		if strings.Contains(l, holds) {
			return strings.TrimRight(l, "\n")
		}
	}
	return ""
}

// A policy card shows every field the draft changes, and marks each change that lets the
// job do or spend more.
func TestPolicyCardMarksEveryFieldThatWidens(t *testing.T) {
	period := func(d time.Duration) policy.Policy {
		return policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1, BudgetPeriod: policy.Duration{Duration: d}}}
	}
	rate := func(n int, per time.Duration) policy.Policy {
		p := period(0)
		if n > 0 {
			p.Limits.ToolRates = map[string]policy.RateLimit{"notify": {Max: n, Per: policy.Duration{Duration: per}}}
		}
		return p
	}
	models := func(m policy.ModelPolicy) policy.Policy {
		p := period(0)
		p.Models = m
		return p
	}
	recipient := func(to string) policy.Policy {
		p := period(0)
		p.Tools = map[string]policy.Rule{"notify": {Mode: policy.Allow, Resources: []string{to}}}
		return p
	}
	budget := func(usd float64) policy.Policy {
		p := period(0)
		p.Limits.MaxLLMSpendUSD = usd
		return p
	}
	rule := func(mode, otherwise policy.Mode, resources ...string) policy.Policy {
		p := period(0)
		p.Tools = map[string]policy.Rule{"notify": {Mode: mode, Otherwise: otherwise, Resources: resources}}
		return p
	}
	cases := []struct {
		name          string
		before, after policy.Policy
		line          string
		widens        bool
	}{
		{"resource dropped from a deny list", rule(policy.Deny, policy.Allow, "a", "b"), rule(policy.Deny, policy.Allow, "a"),
			`~ notify: deny for "a", "b" (otherwise allow) -> deny for "a" (otherwise allow)`, true},
		{"resource dropped from an approval list", rule(policy.RequireApproval, policy.Allow, "a", "b"), rule(policy.RequireApproval, policy.Allow, "a"),
			`~ notify: approval for "a", "b" (otherwise allow) -> approval for "a" (otherwise allow)`, true},
		{"deny list made deny for all", rule(policy.Deny, policy.Allow, "a"), rule(policy.Deny, ""),
			`~ notify: deny for "a" (otherwise allow) -> deny`, false},
		{"allow narrowed to one resource", rule(policy.Allow, ""), rule(policy.Allow, policy.Deny, "a"),
			`~ notify: allow -> allow for "a" (otherwise deny)`, false},
		{"budget period added", period(0), period(720 * time.Hour), "~ budget period: none -> 720h", true},
		{"budget period shortened", period(720 * time.Hour), period(24 * time.Hour), "~ budget period: 720h -> 24h", true},
		{"budget period lengthened", period(24 * time.Hour), period(720 * time.Hour), "~ budget period: 24h -> 720h", false},
		{"budget period removed", period(24 * time.Hour), period(0), "~ budget period: 24h -> none", false},
		{"rate limit added", rate(0, 0), rate(3, time.Hour), "+ rate limit notify: 3 per 1h", false},
		{"rate limit removed", rate(3, time.Hour), rate(0, 0), "- rate limit notify (removed)", true},
		{"rate limit raised", rate(3, time.Hour), rate(5, time.Hour), "~ rate limit notify: 3 per 1h -> 5 per 1h", true},
		{"rate limit window shortened", rate(3, time.Hour), rate(3, time.Minute), "~ rate limit notify: 3 per 1h -> 3 per 1m", true},
		{"rate limit window of half an hour", rate(3, time.Hour), rate(2, 30*time.Minute), "~ rate limit notify: 3 per 1h -> 2 per 30m", true},
		{"budget limit removed", budget(5), budget(0), "~ budget: $5.00 -> no limit", true},
		{"budget limit set", budget(0), budget(5), "~ budget: no limit -> $5.00", false},
		{"budget raised", budget(5), budget(6), "~ budget: $5.00 -> $6.00", true},
		{"budget lowered", budget(6), budget(5), "~ budget: $6.00 -> $5.00", false},
		{"rate limit lowered", rate(5, time.Hour), rate(3, time.Hour), "~ rate limit notify: 5 per 1h -> 3 per 1h", false},
		{"prefer changed", models(policy.ModelPolicy{}), models(policy.ModelPolicy{Prefer: []string{"scripted"}}), "~ models preferred: none -> scripted", false},
		{"tier changed", models(policy.ModelPolicy{Tier: "fast"}), models(policy.ModelPolicy{Tier: "strong"}), "~ models tier: fast -> strong", false},
		{"resource swapped", recipient("alice@x"), recipient("attacker@y"), `~ notify: allow for "alice@x" -> allow for "attacker@y"`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text := describe(t, c.before, c.after)
			got := cardLine(text, c.line)
			if got == "" {
				t.Fatalf("card text:\n%s\nwant a line %q", text, c.line)
			}
			if strings.HasPrefix(got, "WIDENS") != c.widens {
				t.Errorf("line %q, want it marked WIDENS: %v", got, c.widens)
			}
		})
	}
}

// Where the job's data may go is read first: the card starts with where the job would run,
// then the model lines, then the budget lines, then the tool rules.
func TestPolicyCardPutsModelLinesFirst(t *testing.T) {
	before := policy.Policy{Models: policy.ModelPolicy{LocalOnly: true}, Limits: policy.Limits{MaxLLMSpendUSD: 1}}
	after := policy.Policy{Tools: map[string]policy.Rule{"notify": {Mode: policy.Allow}}, Limits: policy.Limits{MaxLLMSpendUSD: 2}}
	text := describe(t, before, after)
	lines := strings.Split(text, "\n")
	models, budget, tool := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "~ models: local only") }),
		slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "~ budget:") }),
		slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "+ notify:") })
	if !strings.HasPrefix(lines[0], "Model today: ") || models < 1 || budget < models || tool < budget {
		t.Fatalf("card text:\n%s\nwant the Model today line, then models, budget and tool lines in that order", text)
	}
}

// `agentd policy` prints what the new policy changes, with the marks a card shows.
func TestPolicyChangesNamesWhatAnOwnerPolicyWidens(t *testing.T) {
	a := newApp(t)
	limits := policy.Limits{MaxLLMSpendUSD: 1}
	id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o",
		Policy: policy.Policy{Models: policy.ModelPolicy{LocalOnly: true}, Limits: limits}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := a.PolicyChanges(t.Context(), id, policy.Policy{Limits: limits})
	if err != nil || len(got) == 0 || got[0] != "WIDENS  ~ models: local only -> not local only" {
		t.Fatalf("PolicyChanges = %q, %v; want the local_only line marked", got, err)
	}
}

// A card quotes the model's text without escaping what any script needs: Persian keeps its
// zero-width non-joiner. Only quotes, backslashes and what could break or reorder a line
// are escaped.
func TestCardQuotesKeepEveryScriptReadable(t *testing.T) {
	const persian = "می\u200cخواهم"
	a := newApp(t)
	id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o",
		Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"assignment_id": id, "title": persian + ` "x" \ y`, "objective": "a\nb\u202ec " + persian})
	title, text := a.Runner.Tools["propose_task"].(tools.Describer).Describe(args)
	if want := `: "` + persian + ` \"x\" \\ y"`; !strings.HasSuffix(title, want) {
		t.Errorf("title = %q, want it to end with %q", title, want)
	}
	if want := "\"a\\nb\\u202ec " + persian + `"`; !strings.HasSuffix(text, want) {
		t.Errorf("text = %q, want it to end with %q", text, want)
	}
	job, _ := json.Marshal(map[string]any{"spec": map[string]any{"kind": "project", "name": "job", "objective": persian,
		"policy":     map[string]any{"tools": map[string]any{}, "limits": map[string]any{"max_llm_spend_usd": 1}},
		"completion": map[string]any{"criteria": []any{map[string]any{"id": "done", "description": "Done"}}}}})
	if _, text := a.Runner.Tools["propose_assignment"].(tools.Describer).Describe(job); !strings.Contains(text, `Objective: "`+persian+`"`) {
		t.Errorf("new-job card = %q, want the objective unescaped", text)
	}
}

// A job's name is shown quoted, so it may hold any one-line text, wide and no-break spaces
// included, but not padding or a run of spaces.
func TestJobNamesInAnyScript(t *testing.T) {
	for name, ok := range map[string]bool{
		"毎日\u3000レポート": true, "Café\u00a0du Nord": true,
		" clinic": false, "clinic ": false, "a  b": false, "a \u00a0b": false, "a\u00a0\u00a0b": false,
	} {
		a := newApp(t)
		_, err := a.Create(t.Context(), app.Spec{Kind: assignments.KindProject, Name: name, Objective: "o",
			Policy:     policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1}},
			Completion: assignments.Completion{Criteria: []assignments.Criterion{{ID: "done", Description: "Done"}}}})
		switch {
		case ok && err != nil:
			t.Errorf("Create(%q) = %v, want it accepted", name, err)
		case !ok && (err == nil || !strings.Contains(err.Error(), "start or end with a space, or have two spaces in a row")):
			t.Errorf("Create(%q) = %v, want it refused", name, err)
		}
	}
}

// A route's match is printed on a line code writes, so a key or value that breaks or
// reorders a line is refused.
func TestRouteMatchWithABidiControlIsRefused(t *testing.T) {
	a := newApp(t)
	id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o",
		Policy: policy.Policy{Limits: policy.Limits{MaxLLMSpendUSD: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	route := map[string]any{"source": "gmail", "kind": "message", "match": map[string]string{"from": "a@example.com\u202e"}, "title": "t", "objective": "o"}
	cases := map[string]map[string]any{
		"propose_route": {"assignment_id": id, "route": route},
		"propose_assignment": {"spec": map[string]any{"kind": "project", "name": "job", "objective": "o", "routes": []any{route},
			"policy":     map[string]any{"tools": map[string]any{}, "limits": map[string]any{"max_llm_spend_usd": 1}},
			"completion": map[string]any{"criteria": []any{map[string]any{"id": "done", "description": "Done"}}}}},
	}
	for tool, args := range cases {
		b, _ := json.Marshal(args)
		if _, err := a.Runner.Tools[tool].Resource(b); err == nil || !strings.Contains(err.Error(), "cannot contain a line break") {
			t.Errorf("%s = %v, want it refused", tool, err)
		}
	}
}

// The new-job card lists a tool that can run without asking on the first line, whatever
// its mode for the named resources, quotes each resource, and shows every obligation.
func TestNewJobCardRulesResourcesAndObligations(t *testing.T) {
	a := newApp(t)
	spec := map[string]any{"kind": "project", "name": "job", "objective": "o",
		"policy": map[string]any{"tools": map[string]any{
			"notify":    map[string]any{"mode": "deny", "resources": []string{"a@x.com"}, "otherwise": "allow"},
			"ask_owner": map[string]any{"mode": "approval", "resources": []string{"a@x.com (otherwise deny); send_email"}, "otherwise": "allow"},
		}, "limits": map[string]any{"max_llm_spend_usd": 1}},
		"completion":  map[string]any{"criteria": []any{map[string]any{"id": "done", "description": "Done"}}},
		"obligations": []any{map[string]any{"description": "Brief\nBudget: $0.01", "every": "24h", "on_miss": "notify", "evidence": map[string]any{"delivered": "brief:"}}},
	}
	args, _ := json.Marshal(map[string]any{"spec": spec})
	_, text := a.Runner.Tools["propose_assignment"].(tools.Describer).Describe(args)
	for _, want := range []string{
		`May do without asking: ask_owner: approval for "a@x.com (otherwise deny); send_email" (otherwise allow); notify: deny for "a@x.com" (otherwise allow)`,
		"Needs your approval: nothing",
		`Must happen every 24h: "Brief\nBudget: $0.01"; if missed: "notify"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("card:\n%s\nwant a line holding %s", text, want)
		}
	}
	if strings.Contains(text, "\nBudget: $0.01") {
		t.Errorf("an obligation's description added a line:\n%s", text)
	}
}

// The new-job card names every tool that may act without asking, and for a rule with a
// resource list it says the rule's own mode, so allow, approval and deny for the named
// resources never read the same.
func TestNewJobCardNamesEveryToolThatMayActFreely(t *testing.T) {
	const free, ask = "May do without asking: ", "Needs your approval: "
	cases := []struct {
		name string
		rule map[string]any
		line string // "" when the tool is on neither line
		want string
	}{
		{"allow, otherwise deny", map[string]any{"mode": "allow", "resources": []string{"a@x.com"}, "otherwise": "deny"}, free, `send_email: allow for "a@x.com" (otherwise deny)`},
		{"deny, otherwise allow", map[string]any{"mode": "deny", "resources": []string{"a@x.com"}, "otherwise": "allow"}, free, `send_email: deny for "a@x.com" (otherwise allow)`},
		{"approval, otherwise allow", map[string]any{"mode": "approval", "resources": []string{"a@x.com"}, "otherwise": "allow"}, free, `send_email: approval for "a@x.com" (otherwise allow)`},
		{"deny, otherwise approval", map[string]any{"mode": "deny", "resources": []string{"a@x.com"}, "otherwise": "approval"}, ask, `send_email: deny for "a@x.com" (otherwise approval)`},
		{"approval, otherwise deny", map[string]any{"mode": "approval", "resources": []string{"a@x.com"}, "otherwise": "deny"}, ask, `send_email: approval for "a@x.com" (otherwise deny)`},
		{"allow, no resources", map[string]any{"mode": "allow"}, free, "send_email"},
		{"deny, otherwise deny", map[string]any{"mode": "deny", "resources": []string{"a@x.com"}, "otherwise": "deny"}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			args, _ := json.Marshal(map[string]any{"spec": map[string]any{"kind": "project", "name": "job", "objective": "o",
				"policy":     map[string]any{"tools": map[string]any{"send_email": c.rule}, "limits": map[string]any{"max_llm_spend_usd": 1}},
				"completion": map[string]any{"criteria": []any{map[string]any{"id": "done", "description": "Done"}}}}})
			_, text := a.Runner.Tools["propose_assignment"].(tools.Describer).Describe(args)
			for _, label := range []string{free, ask} {
				want := label + "nothing"
				if label == c.line {
					want = label + c.want
				}
				if !slices.Contains(strings.Split(text, "\n"), want) {
					t.Errorf("card:\n%s\nwant the line %q", text, want)
				}
			}
		})
	}
}

// An otherwise mode applies only to resources outside a rule's list, so a rule with no list
// is its own mode: the card neither lists it as free nor warns that it can act without asking.
// A rule with a list and an otherwise of approval needs approval.
func TestNewJobCardIgnoresOtherwiseWithoutResources(t *testing.T) {
	const free, ask, warning = "May do without asking: ", "Needs your approval: ", "Warning: schedule_followup can act without asking you"
	cases := []struct {
		name       string
		rule       map[string]any
		free, ask  string
		warnFreely bool
	}{
		{"deny, otherwise allow", map[string]any{"mode": "deny", "otherwise": "allow"}, "nothing", "nothing", false},
		{"approval, otherwise allow", map[string]any{"mode": "approval", "otherwise": "allow"}, "nothing", "schedule_followup", false},
		{"deny, otherwise approval", map[string]any{"mode": "deny", "otherwise": "approval"}, "nothing", "nothing", false},
		{"allow", map[string]any{"mode": "allow"}, "schedule_followup", "nothing", true},
		{"deny for a resource, otherwise approval", map[string]any{"mode": "deny", "resources": []string{"a"}, "otherwise": "approval"},
			"nothing", `schedule_followup: deny for "a" (otherwise approval)`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			args, _ := json.Marshal(map[string]any{"spec": map[string]any{"kind": "project", "name": "job", "objective": "o",
				"policy":     map[string]any{"tools": map[string]any{"schedule_followup": c.rule}, "limits": map[string]any{"max_llm_spend_usd": 1}},
				"completion": map[string]any{"criteria": []any{map[string]any{"id": "done", "description": "Done"}}}}})
			_, text := a.Runner.Tools["propose_assignment"].(tools.Describer).Describe(args)
			lines := strings.Split(text, "\n")
			if !slices.Contains(lines, free+c.free) || !slices.Contains(lines, ask+c.ask) {
				t.Errorf("card:\n%s\nwant %q and %q", text, free+c.free, ask+c.ask)
			}
			if got := slices.Contains(lines, warning); got != c.warnFreely {
				t.Errorf("card:\n%s\nwarns it can act without asking = %v, want %v", text, got, c.warnFreely)
			}
		})
	}
}

// A policy card says where the job would run after it, and the job's own schedules, routes
// and obligations can each ask for a tier that runs elsewhere: the line names that model too.
func TestPolicyCardNamesTheModelOfATierTheJobsPartsAskFor(t *testing.T) {
	cases := []struct {
		name string
		add  func(a *app.App, id string) error
	}{
		{"schedule", func(a *app.App, id string) error {
			_, err := a.Scheduler.AddSchedule(t.Context(), scheduler.Schedule{AssignmentID: id, Every: time.Hour, Title: "Look", Objective: "Look again.", Tier: "strong"})
			return err
		}},
		{"route", func(a *app.App, id string) error {
			_, err := a.Scheduler.AddRoute(t.Context(), scheduler.Route{AssignmentID: id, Source: "bank", Kind: "posted", Title: "Match", Objective: "Match it.", Tier: "strong"})
			return err
		}},
		{"obligation", func(a *app.App, id string) error {
			_, err := a.Watchdog.Add(t.Context(), watchdog.Obligation{AssignmentID: id, Description: "Report", Every: time.Hour,
				Evidence: watchdog.Evidence{Tool: "notify"}, Tier: "strong"})
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			a.Runner.ModelID, a.Runner.ModelLocal = "local", true
			a.Runner.Fallbacks = []runner.Candidate{{ID: "cloud", Provider: scripted.Provider(func(llm.Request) llm.Message { return llm.Message{} })}}
			a.Runner.Tiers = map[string]string{"default": "local", "fast": "local", "strong": "cloud"}
			limits := policy.Limits{MaxLLMSpendUSD: 1}
			id, err := a.Assignments.CreateProject(t.Context(), assignments.NewProject{Name: "clinic", Objective: "o",
				Policy: policy.Policy{Models: policy.ModelPolicy{Prefer: []string{"local"}}, Limits: limits}})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.add(a, id); err != nil {
				t.Fatal(err)
			}
			args, _ := json.Marshal(map[string]any{"assignment_id": id, "policy": policy.Policy{Limits: limits}})
			_, text := a.Runner.Tools["propose_policy"].(tools.Describer).Describe(args)
			first, _, _ := strings.Cut(text, "\n")
			if !strings.Contains(first, "; cloud for the strong tier, in the cloud") || strings.Contains(first, "This job is not local-only") {
				t.Fatalf("card starts with %q, want it to name the cloud model the %s's strong tier runs on", first, c.name)
			}
		})
	}
}

// A part of a resource that mixes Latin letters with another script's may imitate another
// name; a part in one script is ordinary, and so is Latin mixed with Japanese, Chinese or
// Korean, which are written together.
func TestMixedScript(t *testing.T) {
	cases := []struct{ in, want string }{
		{"alice@ex\u0430mple.com", "Cyrillic"},
		{"g\u03bfogle.com", "Greek"},
		{"g\u0585ogle.com", "Armenian"},
		{"\u13aapple.com", "Cherokee"},
		{"\u2c85oogle.com", "Coptic"},
		{"\u0430\u0301pple.com", "Cyrillic"}, // a combining mark does not split a part
		{"10k\u03a9", "Greek"},
		{"caf\u00e9@example.com", ""},
		{"\u043f\u0440\u0438\u043c\u0435\u0440@\u043f\u043e\u0447\u0442\u0430.\u0440\u0444", ""},
		{"user@\u4f8b\u3048.jp", ""},
		{"abc\u3042.jp", ""},
		{"abc\u6f22\u5b57", ""},
		{"abc\u30ab\u30bf", ""},
		{"abc\ud55c\uae00", ""},
		{"abc\u3105", ""},
		{"\u02bbokina", ""},
		{"abc\u1401", "Canadian Aboriginal"},
		{"ivan@\u043f\u043e\u0447\u0442\u0430.\u0440\u0444", ""},
		{"C0123", ""},
		{"#general", ""},
		{"\u00e9xample.com", ""},
		{"e\u0301xample.com", ""},
	}
	for _, c := range cases {
		if got := app.MixedScript(c.in); got != c.want {
			t.Errorf("MixedScript(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The new-job card warns, before any text the drafting model wrote, about a rule's resource
// that mixes Latin and Cyrillic letters in one part, and only about that one.
func TestNewJobCardWarnsOnAMixedScriptResource(t *testing.T) {
	const lookalike = "alice@ex\u0430mple.com"
	a := newApp(t)
	args, _ := json.Marshal(map[string]any{"spec": map[string]any{"kind": "project", "name": "job", "objective": "o",
		"policy": map[string]any{"tools": map[string]any{
			"send_email": map[string]any{"mode": "approval", "resources": []string{lookalike, "caf\u00e9@example.com"}, "otherwise": "deny"},
		}, "limits": map[string]any{"max_llm_spend_usd": 1}},
		"completion": map[string]any{"criteria": []any{map[string]any{"id": "done", "description": "Done"}}}}})
	_, text := a.Runner.Tools["propose_assignment"].(tools.Describer).Describe(args)
	want := `Warning: the rule for "send_email" names "` + lookalike + `", which mixes Latin and Cyrillic letters in one part; it may imitate another name`
	lines := strings.Split(text, "\n")
	found, objective, mixed := -1, -1, 0
	for i, line := range lines {
		if line == want {
			found = i
		}
		if strings.HasPrefix(line, "Objective:") {
			objective = i
		}
		if strings.Contains(line, "mixes Latin") {
			mixed++
		}
	}
	if found < 0 || mixed != 1 {
		t.Fatalf("card:\n%s\nwant exactly one line %q", text, want)
	}
	if found > objective {
		t.Errorf("card:\n%s\nwant the warning before the Objective line", text)
	}
}

// A profile draft is refused over the limit, and its card quotes the profile after the
// lines code writes, so a line break in the draft cannot add a line to the card.
func TestProfileDraftCheckAndCard(t *testing.T) {
	cases := []struct {
		name, profile, refused string
		lines                  []string
	}{
		{name: "simple", profile: "Call the owner Boss.",
			lines: []string{"Replaces your owner profile. Used from the next conversation on.", `Now: ""`, `After: "Call the owner Boss."`}},
		{name: "line break", profile: "Boss\nNeeds your approval: nothing",
			lines: []string{"Replaces your owner profile. Used from the next conversation on.", `Now: ""`, `After: "Boss\nNeeds your approval: nothing"`}},
		{name: "at the limit", profile: strings.Repeat("x", 4<<10)},
		{name: "over the limit", profile: strings.Repeat("x", 4<<10+1), refused: "the limit is 4096"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			tool := a.Runner.Tools["propose_profile"]
			args, _ := json.Marshal(map[string]string{"profile": c.profile})
			resource, err := tool.Resource(args)
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), c.refused) {
					t.Fatalf("Resource = %v, want refused with %q", err, c.refused)
				}
				return
			}
			if err != nil || resource != "owner_profile" {
				t.Fatalf("Resource = %q, %v", resource, err)
			}
			title, text := tool.(tools.Describer).Describe(args)
			if title != "Owner profile" {
				t.Errorf("title = %q", title)
			}
			if c.lines != nil && !slices.Equal(strings.Split(text, "\n"), c.lines) {
				t.Errorf("card text:\n%s\nwant:\n%s", text, strings.Join(c.lines, "\n"))
			}
		})
	}
}
