package runner_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"agentd/internal/llm"
	"agentd/internal/policy"
	"agentd/internal/runner"
	"agentd/internal/tasks"
	"agentd/internal/testutil/airline"
)

type outage struct {
	failAfter int32
	calls     atomic.Int32
	inner     llm.Provider
}

func (f *outage) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if f.calls.Add(1) > f.failAfter {
		return llm.Response{}, errors.New("503 overloaded")
	}
	return f.inner.Complete(ctx, req)
}

func withModels(t *testing.T, h *harness, cloud llm.Provider, local llm.Provider, change func(*policy.Policy)) {
	t.Helper()
	h.app.Runner.Model, h.app.Runner.ModelID, h.app.Runner.ModelLocal = cloud, "anthropic", false
	h.app.Runner.Fallbacks = []runner.Candidate{{ID: "ollama/qwen", Provider: local, Local: true}}
	if change != nil {
		p := airline.Policy
		change(&p)
		if _, err := h.app.Assignments.SetPolicy(context.Background(), h.assignmentID, p, "test"); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *harness) runModel() string {
	var id string
	if err := h.db.QueryRow(`SELECT model_id FROM runs WHERE task_id = ?`, h.taskID).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	return id
}

// A model that is not configured now is not local when the question is what it may be
// shown, and may be local when the question is what it wrote.
func TestLocalAndMayBeLocal(t *testing.T) {
	r := &runner.Runner{ModelID: "anthropic", Fallbacks: []runner.Candidate{{ID: "ollama/qwen", Local: true}}}
	for _, c := range []struct {
		id                string
		local, mayBeLocal bool
	}{
		{"ollama/qwen", true, true},
		{"anthropic", false, false},
		{"removed", false, true},
		{"", false, true},
	} {
		if got := r.IsLocal(c.id); got != c.local {
			t.Errorf("IsLocal(%q) = %v, want %v", c.id, got, c.local)
		}
		if got := r.MayBeLocal(c.id); got != c.mayBeLocal {
			t.Errorf("MayBeLocal(%q) = %v, want %v", c.id, got, c.mayBeLocal)
		}
	}
}

func TestOutageBeforeTheFirstReplyFallsBack(t *testing.T) {
	h := newHarness(t, airline.Script)
	withModels(t, h, &outage{failAfter: 0}, h.model, nil)
	h.drain()
	if got := h.runModel(); got != "ollama/qwen" {
		t.Fatalf("run model = %q, want switched to the fallback", got)
	}
	if got := h.count(`SELECT COUNT(*) FROM audit_log WHERE operation = 'run.model_switched'`); got != 1 {
		t.Fatalf("model switches = %d, want 1", got)
	}
	if h.task().Status == tasks.Blocked || h.task().Status == tasks.Retryable {
		t.Fatalf("task = %s, want it to make progress on the fallback", h.task().Status)
	}
}

func TestNoSwitchAfterTheRunHasStarted(t *testing.T) {
	h := newHarness(t, airline.Script)
	withModels(t, h, &outage{failAfter: 1, inner: h.model}, h.model, nil)
	_, _ = h.app.Runner.RunOnce(context.Background(), "w") // the model fails on purpose; the pinned run model is what is checked
	if got := h.runModel(); got != "anthropic" {
		t.Fatalf("run model = %q, want it pinned once a reply exists", got)
	}
	if got := h.count(`SELECT COUNT(*) FROM audit_log WHERE operation = 'run.model_switched'`); got != 0 {
		t.Fatal("switched provider mid-conversation")
	}
}

func TestLocalOnlyAssignmentNeverReachesTheCloud(t *testing.T) {
	h := newHarness(t, airline.Script)
	cloud := &outage{failAfter: 1000, inner: h.model}
	local := &outage{failAfter: 0}
	withModels(t, h, cloud, local, func(p *policy.Policy) { p.Models.LocalOnly = true })
	_, _ = h.app.Runner.RunOnce(context.Background(), "w") // the local model fails on purpose; which model was called is what is checked
	if cloud.calls.Load() != 0 {
		t.Fatal("a local-only assignment called the cloud model")
	}
	if got := h.runModel(); got != "ollama/qwen" {
		t.Fatalf("run model = %q", got)
	}
}

func TestRunWithProviderDataStaysPinned(t *testing.T) {
	h := newHarness(t, airline.Script)
	h.app.Runner.Model = &native{inner: h.model}
	h.drain()
	h.expectStatus(tasks.WaitingApproval)
	h.app.Runner.ModelID = "something-else"
	h.decideOnly(true)
	h.drain()
	h.expectStatus(tasks.Blocked)
	if got := h.runModel(); got != "scripted" {
		t.Fatalf("run model = %q, want it left pinned", got)
	}
}

func TestNoAllowedModelBlocks(t *testing.T) {
	h := newHarness(t, airline.Script)
	withModels(t, h, h.model, h.model, func(p *policy.Policy) { p.Models.Allowed = []string{"anthropic/claude-haiku-5-5"} })
	h.drain()
	h.expectStatus(tasks.Blocked)
}

type native struct{ inner llm.Provider }

func (n *native) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	resp, err := n.inner.Complete(ctx, req)
	resp.Message.Native = &llm.Native{Provider: "test", Payload: []byte(`{}`)}
	return resp, err
}

// keeper is a chooser whose tasks keep the model their run opened on.
type keeper struct{ err error }

func (keeper) ConversationModel(context.Context, string) string { return "" }

func (k keeper) KeepsModel(context.Context, string) (bool, error) { return k.err == nil, k.err }

func (keeper) LocalOnly(context.Context, string) (bool, error) { return false, nil }

// holder is a chooser whose tasks run only on local models. It may also name a
// conversation's model, and may fail to tell.
type holder struct {
	conversation string
	err          error
}

func (h holder) ConversationModel(context.Context, string) string { return h.conversation }

func (holder) KeepsModel(context.Context, string) (bool, error) { return false, nil }

func (h holder) LocalOnly(context.Context, string) (bool, error) { return h.err == nil, h.err }

// A task held on local models is resolved, moved and repinned like any other, but only
// among local models, and is blocked when there is none. The cloud model is never called.
func TestATaskHeldLocalNeverReachesTheCloud(t *testing.T) {
	toolCall := llm.Message{ToolCalls: []llm.ToolCall{{ID: "x", Name: "update_state", Arguments: json.RawMessage(`{"state":{}}`)}}}
	tools := map[string]policy.Rule{"update_state": {Mode: policy.Allow}}
	// cloudFirst makes the cloud model the default, the conversation's choice, the
	// assignment's preference and every tier, and keeps this many local models after it.
	cloudFirst := func(c *catalogue, locals int) policy.Policy {
		rt := c.app.Runner
		small := runner.Candidate{ID: rt.ModelID, Alias: rt.ModelAlias, Provider: rt.Model, Local: true}
		big, claude := rt.Fallbacks[0], rt.Fallbacks[1]
		rt.Model, rt.ModelID, rt.ModelAlias, rt.ModelLocal = claude.Provider, claude.ID, claude.Alias, false
		rt.Fallbacks = []runner.Candidate{small, big}[:locals]
		rt.Tiers = map[string]string{"fast": "claude", "default": "claude", "strong": "claude"}
		rt.Chooser = holder{conversation: "claude"}
		return policy.Policy{Tools: tools, Models: policy.ModelPolicy{Prefer: []string{"claude"}, Tier: "strong"}}
	}
	// state is what a subtest checks: the task, the models called in order, and its run's model.
	state := func(c *catalogue, task string) (tasks.Task, string, string) {
		c.t.Helper()
		got, err := c.app.Tasks.Get(c.ctx, task)
		if err != nil {
			c.t.Fatal(err)
		}
		c.mu.Lock()
		used := strings.Join(c.used, ",")
		c.mu.Unlock()
		var model sql.NullString
		if err := c.app.DB.QueryRow(`SELECT (SELECT model_id FROM runs WHERE task_id = ?)`, task).Scan(&model); err != nil {
			c.t.Fatal(err)
		}
		return got, used, model.String
	}

	t.Run("at open, a cloud choice, preference, tier and default are skipped", func(t *testing.T) {
		c := newCatalogue(t)
		p := cloudFirst(c, 2)
		task, err := c.app.Tasks.Create(c.ctx, tasks.NewTask{AssignmentID: c.project(p), Title: "t", Objective: "o"})
		if err != nil {
			t.Fatal(err)
		}
		// An owner's choice recorded before the task was held.
		if _, err := c.app.DB.Exec(`UPDATE tasks SET model_override = 'claude' WHERE id = ?`, task); err != nil {
			t.Fatal(err)
		}
		chosen := c.drain(task)
		got, used, model := state(c, task)
		if got.Status != tasks.Completed || used != "ollama/small" || model != "ollama/small" {
			t.Fatalf("task = %s on %q, calls to %q; want it completed on ollama/small only", got.Status, model, used)
		}
		for _, want := range []string{`"source":"default"`, "task_override anthropic/claude: not allowed", "conversation anthropic/claude: not allowed",
			"assignment_prefer anthropic/claude: not allowed", "tier:strong anthropic/claude: not allowed"} {
			if !strings.Contains(chosen, want) {
				t.Errorf("selection = %s, want it to contain %q", chosen, want)
			}
		}
	})

	t.Run("with no local model the task is blocked before any call", func(t *testing.T) {
		c := newCatalogue(t)
		p := cloudFirst(c, 0)
		task, _ := c.run(c.project(p), tasks.NewTask{})
		got, used, model := state(c, task)
		if got.Status != tasks.Blocked || used != "" || model != "" || !strings.Contains(string(got.Result), "model policy") {
			t.Fatalf("task = %s %s with run model %q, calls to %q; want it blocked with no run and no call", got.Status, got.Result, model, used)
		}
	})

	t.Run("an error before the first reply falls back to the next local model", func(t *testing.T) {
		c := newCatalogue(t)
		rt := c.app.Runner
		rt.Fallbacks[0], rt.Fallbacks[1] = rt.Fallbacks[1], rt.Fallbacks[0] // small, claude, big
		rt.Chooser = holder{}
		c.fail = 1
		task, _ := c.run(c.project(policy.Policy{}), tasks.NewTask{})
		got, used, model := state(c, task)
		if got.Status != tasks.Completed || used != "ollama/small,ollama/big" || model != "ollama/big" {
			t.Fatalf("task = %s on %q, calls to %q; want small to fail and big to answer", got.Status, model, used)
		}
	})

	t.Run("an error with no other local model fails every attempt on the local one", func(t *testing.T) {
		c := newCatalogue(t)
		rt := c.app.Runner
		rt.Fallbacks = rt.Fallbacks[1:] // small, claude
		rt.Chooser = holder{}
		c.fail = 100
		task, _ := c.run(c.project(policy.Policy{}), tasks.NewTask{})
		got, used, model := state(c, task)
		if got.Status != tasks.Blocked || strings.Contains(used, "claude") || used == "" || model != "ollama/small" || got.ModelTier != "strong" {
			t.Fatalf("task = %s tier %q on %q, calls to %q; want it blocked on ollama/small after escalating, with no cloud call",
				got.Status, got.ModelTier, model, used)
		}
	})

	for _, tc := range []struct {
		name    string
		allowed []string
		status  string
		model   string
		used    string
	}{
		{"a policy edit mid-run repins to a local model", []string{"anthropic/claude", "ollama/big"}, tasks.Completed, "ollama/big", "ollama/big"},
		{"a policy edit mid-run that leaves only the cloud model blocks", []string{"anthropic/claude"}, tasks.Blocked, "ollama/small", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCatalogue(t)
			rt := c.app.Runner
			rt.Fallbacks[0], rt.Fallbacks[1] = rt.Fallbacks[1], rt.Fallbacks[0] // small, claude, big
			rt.Chooser = holder{}
			project := c.project(policy.Policy{Tools: tools})
			rt.Model = scriptedNative(func() llm.Message {
				a, _ := c.app.Assignments.Get(c.ctx, project)
				a.Policy.Models.Allowed = tc.allowed
				if _, err := c.app.Assignments.SetPolicy(c.ctx, project, a.Policy, "owner"); err != nil {
					t.Error(err)
				}
				return toolCall
			})
			task, _ := c.run(project, tasks.NewTask{})
			got, used, model := state(c, task)
			if got.Status != tc.status || used != tc.used || model != tc.model {
				t.Fatalf("task = %s %s on %q, later calls to %q; want %s on %q with calls to %q", got.Status, got.Result, model, used, tc.status, tc.model, tc.used)
			}
		})
	}

	t.Run("the owner cannot choose a cloud model for the task", func(t *testing.T) {
		c := newCatalogue(t)
		c.app.Runner.Chooser = holder{}
		task, err := c.app.Tasks.Create(c.ctx, tasks.NewTask{AssignmentID: c.project(policy.Policy{}), Title: "t", Objective: "o"})
		if err != nil {
			t.Fatal(err)
		}
		msg, err := c.app.Runner.SetTaskModel(c.ctx, task, "claude", "owner")
		if err == nil || !strings.Contains(err.Error(), "runs only on local models") || !strings.Contains(err.Error(), "anthropic/claude is not a local model") {
			t.Fatalf("SetTaskModel(claude) = %q, %v; want it refused because the task stays on local models", msg, err)
		}
		if got, _, _ := state(c, task); got.ModelOverride != "" {
			t.Fatalf("model_override = %q, want nothing recorded", got.ModelOverride)
		}
		if msg, err := c.app.Runner.SetTaskModel(c.ctx, task, "big", "owner"); err != nil || !strings.Contains(msg, "will use big") {
			t.Fatalf("SetTaskModel(big) = %q, %v; want a local choice accepted", msg, err)
		}
		c.drain(task)
		if _, used, model := state(c, task); used != "ollama/big" || model != "ollama/big" {
			t.Fatalf("run on %q, calls to %q; want the local choice used", model, used)
		}
	})

	down := errors.New("database is locked")
	for _, tc := range []struct {
		name string
		// before runs the task as far as its first tool call, or not at all.
		before bool
	}{{"when the hold cannot be read at open, no model is called", false}, {"when the hold cannot be read mid-run, no model is called", true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCatalogue(t)
			rt := c.app.Runner
			project := c.project(policy.Policy{Tools: tools})
			task, err := c.app.Tasks.Create(c.ctx, tasks.NewTask{AssignmentID: project, Title: "t", Objective: "o"})
			if err != nil {
				t.Fatal(err)
			}
			steps := 0
			rt.Model = scriptedNative(func() llm.Message {
				steps++
				rt.Chooser = holder{err: down}
				return toolCall
			})
			if !tc.before {
				rt.Chooser = holder{err: down}
			}
			c.drain(task)
			got, used, _ := state(c, task)
			want := 0
			if tc.before {
				want = 1
			}
			if got.Status != tasks.Blocked || !strings.Contains(string(got.Result), down.Error()) || steps != want || used != "" {
				t.Fatalf("task = %s %s after %d calls to its model and calls to %q; want it blocked after %d calls", got.Status, got.Result, steps, used, want)
			}
			if _, err := rt.SetTaskModel(c.ctx, task, "big", "owner"); !errors.Is(err, down) {
				t.Fatalf("SetTaskModel = %v, want the error", err)
			}
		})
	}
}

func TestARunThatKeepsItsModelIsBlockedNeverMoved(t *testing.T) {
	toolCall := llm.Message{ToolCalls: []llm.ToolCall{{ID: "x", Name: "update_state", Arguments: json.RawMessage(`{"state":{}}`)}}}
	for _, tc := range []struct {
		name string
		keep keeper
		// reply answers each call to the model the run opened on; step counts from 1.
		reply  func(c *catalogue, project, task string, step int) llm.Message
		status string
		result string
		steps  int
	}{
		{"pinned model no longer allowed", keeper{}, func(c *catalogue, project, _ string, _ int) llm.Message {
			a, _ := c.app.Assignments.Get(c.ctx, project)
			a.Policy.Models.Allowed = []string{"ollama/big", "anthropic/claude"}
			if _, err := c.app.Assignments.SetPolicy(c.ctx, project, a.Policy, "owner"); err != nil {
				c.t.Error(err)
			}
			return toolCall
		}, tasks.Blocked, `this run is pinned to model \"ollama/small\", which is no longer configured or allowed, and its conversation cannot be replayed on another model`, 1},
		{"owner override mid-run", keeper{}, func(c *catalogue, _, task string, step int) llm.Message {
			if step > 1 {
				return llm.Message{Content: "done"}
			}
			if _, err := c.app.Runner.SetTaskModel(c.ctx, task, "big", "owner"); err != nil {
				c.t.Error(err)
			}
			return toolCall
		}, tasks.Completed, "done", 2},
		{"provider error before the first reply", keeper{}, func(*catalogue, string, string, int) llm.Message {
			return llm.Message{Content: "FAIL"}
		}, tasks.Blocked, "model: overloaded", 3},
		{"the chooser cannot tell", keeper{err: errors.New("database is locked")}, func(*catalogue, string, string, int) llm.Message {
			return llm.Message{Content: "done"}
		}, tasks.Blocked, "database is locked", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCatalogue(t)
			c.app.Runner.Chooser = tc.keep
			project := c.project(policy.Policy{Tools: map[string]policy.Rule{"update_state": {Mode: policy.Allow}}})
			task, err := c.app.Tasks.Create(c.ctx, tasks.NewTask{AssignmentID: project, Title: "t", Objective: "o"})
			if err != nil {
				t.Fatal(err)
			}
			steps := 0
			c.app.Runner.Model = scriptedNative(func() llm.Message {
				steps++
				return tc.reply(c, project, task, steps)
			})
			c.drain(task)

			got, err := c.app.Tasks.Get(c.ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.status || !strings.Contains(string(got.Result), tc.result) {
				t.Fatalf("task = %s %s, want %s with %q", got.Status, got.Result, tc.status, tc.result)
			}
			c.mu.Lock()
			others := slices.Clone(c.used)
			c.mu.Unlock()
			if steps != tc.steps || len(others) != 0 {
				t.Fatalf("calls: %d to the run's model, %v to other models; want %d and none", steps, others, tc.steps)
			}
			var model string
			var switched int
			if err := c.app.DB.QueryRow(`SELECT (SELECT model_id FROM runs WHERE task_id = ?),
				(SELECT COUNT(*) FROM audit_log WHERE operation = 'run.model_switched')`, task).Scan(&model, &switched); err != nil {
				t.Fatal(err)
			}
			if model != "ollama/small" || switched != 0 {
				t.Fatalf("run model = %s after %d switches, want it left on ollama/small", model, switched)
			}
		})
	}
}

func TestChoosingAModelForATaskThatKeepsItsModelSaysItWillNotMove(t *testing.T) {
	down := errors.New("database is locked")
	for _, tc := range []struct {
		name    string
		chooser runner.ModelChooser
		err     error
		want    []string
		not     []string
	}{
		{"a task that keeps its model", keeper{}, nil, []string{"keeps the model"}, []string{"will use", "This sends"}},
		{"an ordinary task", nil, nil, []string{"will use claude", "This sends the task's content to anthropic"}, []string{"keeps the model"}},
		{"the chooser cannot tell", keeper{err: down}, down, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCatalogue(t)
			c.app.Runner.Chooser = tc.chooser
			task, err := c.app.Tasks.Create(c.ctx, tasks.NewTask{AssignmentID: c.project(policy.Policy{}), Title: "t", Objective: "o"})
			if err != nil {
				t.Fatal(err)
			}
			msg, err := c.app.Runner.SetTaskModel(c.ctx, task, "claude", "owner")
			if !errors.Is(err, tc.err) || (tc.err != nil && msg != "") {
				t.Fatalf("SetTaskModel = %q, %v; want error %v", msg, err, tc.err)
			}
			for _, want := range tc.want {
				if !strings.Contains(msg, want) {
					t.Errorf("message = %q, want it to contain %q", msg, want)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(msg, not) {
					t.Errorf("message = %q, want it without %q", msg, not)
				}
			}
			var override *string
			if err := c.app.DB.QueryRow(`SELECT model_override FROM tasks WHERE id = ?`, task).Scan(&override); err != nil {
				t.Fatal(err)
			}
			if recorded := override != nil && *override == "claude"; recorded != (tc.err == nil) {
				t.Fatalf("model_override = %v, want it recorded only when the call succeeds", override)
			}
		})
	}
}
