package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"agentd/internal/llm"
	"agentd/internal/logs"
	"agentd/internal/policy"
	"agentd/internal/tasks"
)

type Candidate struct {
	ID       string
	Alias    string
	Provider llm.Provider
	Local    bool
}

// A ModelChooser holds choices of model kept outside the task: the owner's choice for the
// conversation a turn belongs to, and the model of the run that a read-only copy of a
// task's session (a fork) copies.
type ModelChooser interface {
	ConversationModel(ctx context.Context, taskID string) string
	// KeepsModel reports whether the task's run must stay on the model it opened on,
	// whatever its transcript holds. Such a run is blocked, never moved to another model.
	KeepsModel(ctx context.Context, taskID string) (bool, error)
	// LocalOnly reports whether the task may hold details of local-only work and so runs
	// only on local models, whatever its assignment's policy allows.
	LocalOnly(ctx context.Context, taskID string) (bool, error)
}

// limits is an assignment's policy as it applies to one task: a task the chooser holds on
// local models gets the limit a local-only assignment has. An error means the answer is
// not known, and the caller makes no model call.
func (r *Runner) limits(ctx context.Context, taskID string, p policy.Policy) (policy.Policy, error) {
	if r.Chooser == nil {
		return p, nil
	}
	held, err := r.Chooser.LocalOnly(ctx, taskID)
	if err != nil {
		return p, fmt.Errorf("whether task %s stays on local models: %w", taskID, err)
	}
	if held {
		p.Models.LocalOnly = true
	}
	return p, nil
}

var errNoModel = errors.New("no configured model is allowed by this assignment's model policy")

// ErrNoOpening is wrapped by an Opener's error when a task it owns can never be opened, so
// the task blocks at once instead of being retried.
var ErrNoOpening = errors.New("the task's opening cannot be built")

func (r *Runner) candidates(p policy.Policy) []Candidate {
	var out []Candidate
	for _, c := range r.Catalogue() {
		if permitted(p, c) {
			out = append(out, c)
		}
	}
	return out
}

// IsLocal reports whether a configured model keeps data on this machine. A model that is
// not configured now is not local: it answers whether a model may be shown local-only data.
func (r *Runner) IsLocal(id string) bool {
	return r.local(id)
}

func (r *Runner) local(id string) bool {
	c, ok := r.configured(id)
	return ok && c.Local
}

// MayBeLocal reports whether text a model wrote may hold local-only data: true for a local
// model and for a model that is not configured now, which may have been one. It answers
// whether what a model wrote may leave this machine, where IsLocal's answer would be unsafe.
func (r *Runner) MayBeLocal(id string) bool {
	c, ok := r.configured(id)
	return !ok || c.Local
}

func (r *Runner) configured(id string) (Candidate, bool) {
	for _, c := range r.Catalogue() {
		if c.ID == id {
			return c, true
		}
	}
	return Candidate{}, false
}

// Catalogue is every configured model, the default first.
func (r *Runner) Catalogue() []Candidate {
	return append([]Candidate{{ID: r.ModelID, Alias: r.ModelAlias, Provider: r.Model, Local: r.ModelLocal}}, r.Fallbacks...)
}

func (r *Runner) find(value string) (Candidate, bool) {
	for _, c := range r.Catalogue() {
		if c.ID == value || (c.Alias != "" && c.Alias == value) {
			return c, true
		}
	}
	return Candidate{}, false
}

// expand turns a choice (a model id, an alias or a tier) into the model it names, if any.
func (r *Runner) expand(value string) (Candidate, bool) {
	if slices.Contains(policy.Tiers, value) {
		target, ok := r.Tiers[value]
		if !ok {
			return Candidate{}, false
		}
		value = target
	}
	return r.find(value)
}

var ErrUnknownModel = errors.New("no such model is configured; agentd models lists them")

// Choice checks an owner's choice of model: a configured id or alias, a tier, or "auto"
// (no choice, returned as ""). It is checked when set, never first at run time.
func (r *Runner) Choice(value string) (string, error) {
	value = strings.TrimSpace(value)
	switch {
	case value == "auto" || value == "":
		return "", nil
	case slices.Contains(policy.Tiers, value):
		return value, nil
	}
	if _, ok := r.find(value); !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownModel, value)
	}
	return value, nil
}

// permitted applies the assignment's model limits to one candidate.
func permitted(p policy.Policy, c Candidate) bool {
	if p.Models.LocalOnly && !c.Local {
		return false
	}
	return len(p.Models.Allowed) == 0 || slices.Contains(p.Models.Allowed, c.ID)
}

// Resolution is the model chosen for a run and why.
type Resolution struct {
	Model   string   `json:"model"`
	Source  string   `json:"source"`
	Skipped []string `json:"skipped,omitempty"`
}

// resolveModel picks a run's model from the most specific source with an opinion: the
// owner's choice for the task, for the conversation, the assignment's preferences, the
// task's tier, then the default. Every candidate passes the assignment's model limits
// first, so no source can pick a model the policy forbids. There is no model call in it.
func (r *Runner) resolveModel(ctx context.Context, t tasks.Task, p policy.Policy) (Resolution, error) {
	type source struct{ name, value string }
	var sources []source
	if t.ModelOverride != "" {
		sources = append(sources, source{"task_override", t.ModelOverride})
	}
	if r.Chooser != nil {
		if v := r.Chooser.ConversationModel(ctx, t.ID); v != "" {
			sources = append(sources, source{"conversation", v})
		}
	}
	for _, v := range p.Models.Prefer {
		sources = append(sources, source{"assignment_prefer", v})
	}
	tier := t.ModelTier
	if tier == "" {
		tier = p.Models.Tier
	}
	if tier != "" {
		sources = append(sources, source{"tier:" + tier, tier})
	}
	var res Resolution
	for _, s := range sources {
		c, ok := r.expand(s.value)
		switch {
		case !ok:
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s %s: not configured", s.name, s.value))
		case !permitted(p, c):
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s %s: not allowed by this assignment's models policy", s.name, c.ID))
		default:
			res.Model, res.Source = c.ID, s.name
			return res, nil
		}
	}
	cands := r.candidates(p)
	if len(cands) == 0 {
		return res, errNoModel
	}
	res.Model, res.Source = cands[0].ID, "default"
	return res, nil
}

// nextTier is the tier a failed run escalates to.
var nextTier = map[string]string{"fast": "default", "default": "strong", "strong": "strong"}

// keepsModel reports whether a run may only continue on its own model: its transcript
// holds its provider's private data, or the chooser says the task keeps its model.
func (r *Runner) keepsModel(ctx context.Context, taskID string, msgs []llm.Message) (bool, error) {
	if carriesNative(msgs) {
		return true, nil
	}
	if r.Chooser == nil {
		return false, nil
	}
	return r.Chooser.KeepsModel(ctx, taskID)
}

func (r *Runner) pinned(ctx context.Context, rn *run, assignmentID string, p policy.Policy, fixed bool) (llm.Provider, error) {
	cands := r.candidates(p)
	for _, c := range cands {
		if c.ID == rn.Model {
			return c.Provider, nil
		}
	}
	if len(cands) == 0 {
		return nil, errNoModel
	}
	if fixed {
		return nil, fmt.Errorf("this run is pinned to model %q, which is no longer configured or allowed, and its conversation cannot be replayed on another model", rn.Model)
	}
	if err := r.repin(ctx, rn, assignmentID, cands[0].ID, "pinned model no longer configured or allowed"); err != nil {
		return nil, err
	}
	return cands[0].Provider, nil
}

func (r *Runner) fallback(ctx context.Context, rn *run, assignmentID string, p policy.Policy, msgs []llm.Message, fixed bool, cause error) (bool, error) {
	if fixed {
		return false, nil
	}
	for _, m := range msgs {
		if m.Role == llm.RoleAssistant {
			return false, nil
		}
	}
	cands := r.candidates(p)
	for i, c := range cands {
		if c.ID == rn.Model && i+1 < len(cands) {
			return true, r.repin(ctx, rn, assignmentID, cands[i+1].ID, "fallback after error: "+cause.Error())
		}
	}
	return false, nil
}

func (r *Runner) repin(ctx context.Context, rn *run, assignmentID, to, reason string) error {
	now := r.Now()
	tx, err := r.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET model_id = ? WHERE id = ?`, to, rn.ID); err != nil {
		return err
	}
	if err := logs.Record(ctx, tx, now, assignmentID, "runtime", "run.model_switched", rn.ID,
		map[string]string{"from": rn.Model, "to": to, "reason": reason}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	rn.Model = to
	return nil
}

func carriesNative(msgs []llm.Message) bool {
	for _, m := range msgs {
		if m.Native != nil {
			return true
		}
	}
	return false
}

// rechoose applies, at a step boundary, a choice of model made since the run's model was
// resolved (an owner's override or an escalation). A run that keeps its model (fixed)
// stays on it; the change then takes effect on the task's next run.
func (r *Runner) rechoose(ctx context.Context, lease tasks.Lease, taskID string, rn *run, p policy.Policy, fixed bool) error {
	t, err := r.Tasks.Get(ctx, taskID)
	if err != nil {
		return err
	}
	choice, err := r.resolveModel(ctx, t, p)
	if err != nil || choice.Model == rn.Requested {
		return nil
	}
	if fixed && choice.Model != rn.Model {
		return nil
	}
	now := r.Now()
	tx, err := r.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if err := tasks.HoldsLease(ctx, tx, lease, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET model_id = ?, requested_model = ? WHERE id = ?`, choice.Model, choice.Model, rn.ID); err != nil {
		return err
	}
	if err := logs.Record(ctx, tx, now, t.AssignmentID, "runtime", "run.model_switched", rn.ID,
		map[string]any{"from": rn.Model, "to": choice.Model, "reason": "new choice: " + choice.Source, "skipped": choice.Skipped}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	rn.Model, rn.Requested = choice.Model, choice.Model
	return nil
}

// escalate asks for one tier stronger after a run failed because of its model, unless the
// owner chose the task's model.
func (r *Runner) escalate(ctx context.Context, taskID string, p policy.Policy) error {
	t, err := r.Tasks.Get(ctx, taskID)
	if err != nil || t.ModelOverride != "" {
		return err
	}
	from := t.ModelTier
	if from == "" {
		from = p.Models.Tier
	}
	if from == "" {
		from = "default"
	}
	to := nextTier[from]
	if to == from {
		return nil
	}
	now := r.Now()
	tx, err := r.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET model_tier = ? WHERE id = ? AND model_override IS NULL`, to, taskID); err != nil {
		return err
	}
	if err := logs.Record(ctx, tx, now, t.AssignmentID, "runtime", "task.model_escalated", taskID,
		map[string]string{"from": from, "to": to, "reason": "the model failed"}); err != nil {
		return err
	}
	return tx.Commit()
}

// SetTaskModel records the owner's choice of model for a task (an id, alias, tier, or
// "auto" to clear it). The choice is checked against the configured models, the
// assignment's model limits and the task's hold on local models now; the message says
// when it takes effect and warns when the task's content would leave this machine. A task
// that keeps the model its run opened on is told the choice does not move it.
func (r *Runner) SetTaskModel(ctx context.Context, taskID, value, by string) (string, error) {
	choice, err := r.Choice(value)
	if err != nil {
		return "", err
	}
	t, err := r.Tasks.Get(ctx, taskID)
	if err != nil {
		return "", err
	}
	a, err := r.Assignments.Get(ctx, t.AssignmentID)
	if err != nil {
		return "", err
	}
	limited, err := r.limits(ctx, taskID, a.Policy)
	if err != nil {
		return "", err
	}
	current, _ := r.resolveModel(ctx, t, limited)
	warning := ""
	if choice != "" {
		c, ok := r.expand(choice)
		if !ok {
			return "", fmt.Errorf("tier %q is not mapped to a model; agentd models shows the tiers", choice)
		}
		if !permitted(a.Policy, c) {
			return "", fmt.Errorf("%s is not allowed by this assignment's models policy", c.ID)
		}
		if !permitted(limited, c) {
			return "", fmt.Errorf("task %s may hold details of work that keeps its data on this machine, so it runs only on local models, and %s is not a local model", taskID, c.ID)
		}
		if !c.Local && r.local(current.Model) {
			warning = fmt.Sprintf(" This sends the task's content to %s instead of keeping it on this machine.", provider(c.ID))
		}
	}
	msgs, _ := r.Transcript(ctx, taskID)
	fixed, err := r.keepsModel(ctx, taskID, msgs)
	if err != nil {
		return "", err
	}
	now := r.Now()
	tx, err := r.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET model_override = NULLIF(?, ''), updated_at = ? WHERE id = ?`, choice, now.UnixMilli(), taskID); err != nil {
		return "", err
	}
	if err := logs.Record(ctx, tx, now, t.AssignmentID, by, "task.model_set", taskID, map[string]string{"model": choice}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if choice == "" {
		return "The task's model is automatic again." + warning, nil
	}
	when := "It applies from the task's next step."
	switch {
	case carriesNative(msgs):
		when = "The task's current run holds provider-private data, so it finishes on its model; the choice applies from its next run."
	case fixed:
		return fmt.Sprintf("The choice is recorded, but task %s keeps the model its run opened on and is never moved to another, so the choice does not move it.", taskID), nil
	}
	return fmt.Sprintf("Task %s will use %s. %s%s", taskID, choice, when, warning), nil
}

// Describe explains a choice for the owner: the model it names and whether it is local.
func (r *Runner) Describe(choice string) string {
	c, ok := r.expand(choice)
	if !ok {
		return choice + " (not mapped)"
	}
	where := "cloud"
	if c.Local {
		where = "local"
	}
	if c.ID == choice {
		return fmt.Sprintf("%s (%s)", c.ID, where)
	}
	return fmt.Sprintf("%s = %s (%s)", choice, c.ID, where)
}

// Egress reports whether choosing a model moves work from a local model to a cloud one.
func (r *Runner) Egress(from, to string) bool {
	c, ok := r.expand(to)
	return ok && !c.Local && r.local(from)
}

func provider(id string) string {
	name, _, _ := strings.Cut(id, "/")
	return name
}

// Preview resolves the model a new task with this tier would run on under a policy.
func (r *Runner) Preview(ctx context.Context, p policy.Policy, tier string) (Resolution, error) {
	return r.resolveModel(ctx, tasks.Task{ModelTier: tier}, p)
}
