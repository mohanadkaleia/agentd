package app

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"agentd/internal/assignments"
	"agentd/internal/assignments/watchdog"
	"agentd/internal/chat"
	"agentd/internal/llm"
	"agentd/internal/logs"
	"agentd/internal/policy"
	"agentd/internal/scheduler"
	"agentd/internal/tasks"
	"agentd/internal/tools"
)

// ProposalCeilingUSD is the budget above which a proposal card warns the owner.
const ProposalCeilingUSD = 20

// A proposal is a chat tool whose call is a draft: it always waits for the owner's
// approval (tools.OwnerConfirmed), and on approval applies the draft through the same code
// the CLI and API use, in one transaction that also records which action applied it, so a
// crash can be reconciled with certainty.
type proposal struct {
	app      *App
	name     string
	desc     string
	schema   string
	check    func(ctx context.Context, args json.RawMessage) (resource string, err error)
	describe func(args json.RawMessage) (title, text string)
	render   func(args json.RawMessage) string
	apply    func(ctx context.Context, tx *sql.Tx, args json.RawMessage, origin string) (string, error)
	// current, when set, refuses an approved draft whose card no longer shows what applying
	// it would change. It runs in the transaction that applies the draft, and only reads
	// through tx. An owner's edit (EditProposal) does not run it.
	current func(ctx context.Context, tx *sql.Tx, actionID string, args json.RawMessage) error
}

func (p *proposal) Definition() llm.ToolDefinition {
	return llm.ToolDefinition{Name: p.name, Description: p.desc, InputSchema: json.RawMessage(p.schema)}
}
func (p *proposal) Effect() tools.Effect { return tools.EffectWrite }
func (p *proposal) OnlyFor() string      { return chat.ChatKey }
func (p *proposal) NeedsOwner()          {}

func (p *proposal) Resource(args json.RawMessage) (string, error) {
	return p.check(context.Background(), args)
}

func (p *proposal) Describe(args json.RawMessage) (string, string) {
	return p.describe(args)
}

func (p *proposal) Render(args json.RawMessage) string {
	if p.render == nil {
		return ""
	}
	return p.render(args)
}

func (p *proposal) Execute(ctx context.Context, call tools.Invocation) (tools.Result, error) {
	id, err := p.app.applyOnce(ctx, call.ActionID, func(tx *sql.Tx) (string, error) {
		if p.current != nil {
			if err := p.current(ctx, tx, call.ActionID, call.Arguments); err != nil {
				return "", err
			}
		}
		return p.apply(ctx, tx, call.Arguments, call.IdempotencyKey)
	})
	if err != nil {
		return tools.Result{}, fmt.Errorf("%w: %w", tools.ErrNotExecuted, err)
	}
	out, _ := json.Marshal(map[string]string{"applied": p.name, "id": id})
	return tools.Result{Output: out, ExternalID: id}, nil
}

// Reconcile is authoritative: the change and its applied record commit together.
func (p *proposal) Reconcile(ctx context.Context, call tools.Invocation) (tools.Result, tools.Finding, error) {
	var id string
	err := p.app.DB.QueryRowContext(ctx, `SELECT object_id FROM proposal_applied WHERE action_id = ?`, call.ActionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return tools.Result{}, tools.NotHappened, nil
	}
	if err != nil {
		return tools.Result{}, tools.Unknown, err
	}
	out, _ := json.Marshal(map[string]string{"applied": p.name, "id": id})
	return tools.Result{Output: out, ExternalID: id}, tools.Happened, nil
}

func (a *App) applyOnce(ctx context.Context, actionID string, apply func(*sql.Tx) (string, error)) (string, error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	var id string
	err = tx.QueryRowContext(ctx, `SELECT object_id FROM proposal_applied WHERE action_id = ?`, actionID).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if id, err = apply(tx); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO proposal_applied (action_id, object_id, applied_at) VALUES (?, ?, ?)`,
		actionID, id, a.Runner.Now().UnixMilli()); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// pauser pauses an assignment at once: narrowing what runs needs no approval.
type pauser struct{ app *App }

func (p *pauser) Definition() llm.ToolDefinition {
	return llm.ToolDefinition{Name: chat.PauseTool, Description: "Pause a project or responsibility now: no new work starts until the owner resumes it.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"assignment_id":{"type":"string"},"reason":{"type":"string"}},"required":["assignment_id"]}`)}
}
func (p *pauser) Effect() tools.Effect { return tools.EffectWrite }
func (p *pauser) OnlyFor() string      { return chat.ChatKey }
func (p *pauser) Resource(args json.RawMessage) (string, error) {
	var in struct {
		target
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", err
	}
	// Every view of the assignment shows the reason on its status line.
	if err := oneLine("a pause reason", in.Reason); err != nil {
		return "", err
	}
	return in.AssignmentID, p.app.ordinary(context.Background(), in.AssignmentID)
}
func (p *pauser) Execute(ctx context.Context, call tools.Invocation) (tools.Result, error) {
	var in struct {
		target
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(call.Arguments, &in); err != nil {
		return tools.Result{}, fmt.Errorf("%w: %w", tools.ErrNotExecuted, err)
	}
	// The reason is read by every view of the assignment, with no link back to its writer,
	// so the reason a turn that stays on local models wrote is not stored.
	held, err := p.app.Chat.LocalOnly(ctx, call.TaskID)
	if err != nil {
		return tools.Result{}, fmt.Errorf("%w: %w", tools.ErrNotExecuted, err)
	}
	reason := "paused from chat"
	if !held && strings.TrimSpace(in.Reason) != "" {
		reason += ": " + strings.TrimSpace(in.Reason)
	}
	if err := p.app.Assignments.Pause(ctx, in.AssignmentID, assignments.PausedByUser, reason, "chat"); err != nil {
		return tools.Result{}, fmt.Errorf("%w: %w", tools.ErrNotExecuted, err)
	}
	return tools.Result{Output: json.RawMessage(`{"paused":true}`)}, nil
}
func (p *pauser) Reconcile(ctx context.Context, call tools.Invocation) (tools.Result, tools.Finding, error) {
	var in target
	if err := json.Unmarshal(call.Arguments, &in); err != nil {
		return tools.Result{}, tools.Unknown, err
	}
	a, err := p.app.Assignments.Get(ctx, in.AssignmentID)
	if err != nil {
		return tools.Result{}, tools.Unknown, err
	}
	if a.Status == assignments.Paused {
		return tools.Result{Output: json.RawMessage(`{"paused":true}`)}, tools.Happened, nil
	}
	return tools.Result{}, tools.NotHappened, nil
}

type target struct {
	AssignmentID string `json:"assignment_id"`
}

// ordinary refuses built-in assignments and unknown ids as targets.
func (a *App) ordinary(ctx context.Context, id string) error {
	got, err := a.Assignments.Get(ctx, id)
	if errors.Is(err, assignments.ErrNotFound) {
		return fmt.Errorf("no project or responsibility %q; use list_assignments for ids", id)
	}
	if err != nil {
		return err
	}
	if got.Builtin != "" {
		return errors.New("built-in assignments cannot be changed from chat")
	}
	return nil
}

type assignmentProposal struct {
	Spec      Spec       `json:"spec"`
	FirstTask *firstTask `json:"first_task,omitempty"`
}

type firstTask struct {
	Title     string `json:"title"`
	Objective string `json:"objective"`
}

func decode[T any](args json.RawMessage) (T, error) {
	var v T
	dec := json.NewDecoder(strings.NewReader(string(args)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("arguments do not match the schema: %w", err)
	}
	return v, nil
}

// decodeAssignment reads {"spec": {...}, "first_task": {...}}, and also a spec given at the top
// level, which smaller models tend to write.
func decodeAssignment(args json.RawMessage) (assignmentProposal, error) {
	in, err := decode[assignmentProposal](args)
	if err == nil {
		return in, nil
	}
	var probe map[string]json.RawMessage
	if json.Unmarshal(args, &probe) != nil || probe["kind"] == nil {
		return in, err
	}
	first := probe["first_task"]
	delete(probe, "first_task")
	flat, _ := json.Marshal(probe)
	spec, serr := decode[Spec](flat)
	if serr != nil {
		return in, serr
	}
	in = assignmentProposal{Spec: spec}
	if first != nil {
		task, ferr := decode[firstTask](first)
		if ferr != nil {
			return in, ferr
		}
		in.FirstTask = &task
	}
	return in, nil
}

const specSchema = `{"type":"object","description":"The same JSON as an agentd create file.","additionalProperties":false,"properties":{
"kind":{"type":"string","enum":["project","responsibility"],"description":"project: finishes when its criteria are met; responsibility: ongoing"},
"name":{"type":"string","description":"short, lowercase-with-dashes"},
"objective":{"type":"string"},
"policy":{"type":"object","additionalProperties":false,"properties":{
  "tools":{"type":"object","description":"one entry per tool name from list_tools","additionalProperties":{"type":"object","additionalProperties":false,"properties":{
    "mode":{"type":"string","enum":["allow","approval","deny"]},
    "resources":{"type":"array","items":{"type":"string"},"description":"only these targets (recipients, hostnames, channel ids) get mode"},
    "otherwise":{"type":"string","enum":["allow","approval","deny"],"description":"mode for any other target"}},"required":["mode"]}},
  "limits":{"type":"object","additionalProperties":false,"properties":{
    "max_llm_spend_usd":{"type":"number"},
    "budget_period":{"type":"string","description":"like \"720h\"; required for a responsibility"}},"required":["max_llm_spend_usd"]}},
  "required":["tools","limits"]},
"completion":{"type":"object","description":"projects only","additionalProperties":false,"properties":{
  "criteria":{"type":"array","items":{"type":"object","additionalProperties":false,"properties":{
    "id":{"type":"string"},"description":{"type":"string"},
    "event":{"type":"object","description":"optional: an event that proves it","properties":{"source":{"type":"string"},"kind":{"type":"string"},"match":{"type":"object"}}}},
    "required":["description"]}}}},
"notifications":{"type":"object","description":"responsibilities only","additionalProperties":false,"properties":{
  "min_severity":{"type":"string","enum":["info","attention","action"]},"dedup_window":{"type":"string"},"max_per_day":{"type":"integer"}}},
"schedules":{"type":"array","items":{"type":"object","additionalProperties":false,"properties":{"every":{"type":"string"},"title":{"type":"string"},"objective":{"type":"string"}},"required":["every","title","objective"]}},
"routes":{"type":"array","items":{"type":"object","properties":{"source":{"type":"string"},"kind":{"type":"string"},"match":{"type":"object"},"title":{"type":"string"},"objective":{"type":"string"}},"required":["source","kind","title","objective"]}}},
"required":["kind","name","objective","policy"]}`

//nolint:gocyclo // a flat table of proposal tools; the count is the sum of many small independent closures, not one tangled path
func (a *App) proposals() []tools.Tool {
	return []tools.Tool{
		&proposal{app: a, name: "propose_assignment",
			desc: "Draft a new project or responsibility for the owner to approve. Nothing exists until they approve this exact draft. " +
				"Include first_task for work that should start at once.",
			schema: `{"type":"object","properties":{"spec":` + specSchema + `,"first_task":{"type":"object","properties":{"title":{"type":"string"},"objective":{"type":"string"}},"required":["title","objective"]}},"required":["spec"]}`,
			check: func(ctx context.Context, args json.RawMessage) (string, error) {
				in, err := decodeAssignment(args)
				if err != nil {
					return "", err
				}
				if in.FirstTask != nil {
					if err := oneLine("first_task title", in.FirstTask.Title); err != nil {
						return "", err
					}
				}
				return in.Spec.Name, a.checkSpec(in.Spec)
			},
			describe: a.describeAssignment,
			render: func(args json.RawMessage) string {
				in, err := decodeAssignment(args)
				if err != nil {
					return ""
				}
				md, _ := in.Spec.Markdown()
				return md
			},
			apply: func(ctx context.Context, tx *sql.Tx, args json.RawMessage, origin string) (string, error) {
				in, err := decodeAssignment(args)
				if err != nil {
					return "", err
				}
				id, err := a.CreateTx(ctx, tx, in.Spec)
				if err != nil {
					return "", err
				}
				first := in.FirstTask
				if first == nil && in.Spec.Kind == assignments.KindProject {
					first = &firstTask{Title: "Start: " + in.Spec.Name, Objective: in.Spec.Objective}
				}
				if first != nil {
					if _, err := a.Tasks.CreateTx(ctx, tx, tasks.NewTask{AssignmentID: id, OriginKey: origin + ":first",
						Title: first.Title, Objective: first.Objective}); err != nil {
						return "", err
					}
				}
				return id, nil
			}},
		&proposal{app: a, name: "propose_policy",
			desc:   "Draft a replacement policy (tools and limits) for an existing assignment. The owner sees what it widens before approving.",
			schema: `{"type":"object","properties":{"assignment_id":{"type":"string"},"policy":{"type":"object"}},"required":["assignment_id","policy"]}`,
			check: func(ctx context.Context, args json.RawMessage) (string, error) {
				in, err := decode[struct {
					target
					Policy policy.Policy `json:"policy"`
				}](args)
				if err != nil {
					return "", err
				}
				if err := a.ordinary(ctx, in.AssignmentID); err != nil {
					return "", err
				}
				return in.AssignmentID, a.checkPolicy(in.Policy)
			},
			describe: a.describePolicy,
			current:  a.policyUnchanged,
			apply: func(ctx context.Context, tx *sql.Tx, args json.RawMessage, _ string) (string, error) {
				in, err := decode[struct {
					target
					Policy policy.Policy `json:"policy"`
				}](args)
				if err != nil {
					return "", err
				}
				_, err = a.Assignments.SetPolicyTx(ctx, tx, in.AssignmentID, in.Policy, "owner")
				return in.AssignmentID, err
			}},
		&proposal{app: a, name: "propose_schedule",
			desc:   "Draft a recurring check on an existing assignment: every (like \"24h\"), title, objective.",
			schema: `{"type":"object","properties":{"assignment_id":{"type":"string"},"schedule":{"type":"object","properties":{"every":{"type":"string"},"title":{"type":"string"},"objective":{"type":"string"},"skills":{"type":"array","items":{"type":"string"}},"tier":` + tierSchema + `},"required":["every","title","objective"]}},"required":["assignment_id","schedule"]}`,
			check: func(ctx context.Context, args json.RawMessage) (string, error) {
				in, err := decode[struct {
					target
					Schedule ScheduleSpec `json:"schedule"`
				}](args)
				if err != nil {
					return "", err
				}
				if err := a.ordinary(ctx, in.AssignmentID); err != nil {
					return "", err
				}
				if in.Schedule.Every.Duration < 5*time.Minute || in.Schedule.Title == "" || in.Schedule.Objective == "" {
					return "", errors.New("a schedule needs every (5m or more), title and objective")
				}
				if err := oneLine("a schedule title", in.Schedule.Title); err != nil {
					return "", err
				}
				if !policy.ValidTier(in.Schedule.Tier) {
					return "", fmt.Errorf("schedule tier %q is not one of fast, default, strong", in.Schedule.Tier)
				}
				_, err = a.Skills.Resolve(in.Schedule.Skills)
				return in.AssignmentID, err
			},
			describe: func(args json.RawMessage) (string, string) {
				var in struct {
					target
					Schedule ScheduleSpec `json:"schedule"`
				}
				_ = json.Unmarshal(args, &in) // check already validated these arguments; a description is best effort
				return "New schedule on " + a.nameOf(in.AssignmentID), a.modelOf(in.AssignmentID, in.Schedule.Tier) + fmt.Sprintf("Every %s%s: %s\nInstruction (written by the agent): %s",
					shortDuration(in.Schedule.Every.Duration), onTier(in.Schedule.Tier), quoted(in.Schedule.Title), quoted(in.Schedule.Objective))
			},
			apply: func(ctx context.Context, tx *sql.Tx, args json.RawMessage, _ string) (string, error) {
				var in struct {
					target
					Schedule ScheduleSpec `json:"schedule"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				return a.Scheduler.AddScheduleTx(ctx, tx, scheduler.Schedule{AssignmentID: in.AssignmentID, Every: in.Schedule.Every.Duration,
					Skills: in.Schedule.Skills, Title: in.Schedule.Title, Objective: in.Schedule.Objective, Tier: in.Schedule.Tier})
			}},
		&proposal{app: a, name: "propose_route",
			desc:   "Draft a route on an existing assignment: events of a source and kind (optionally matching payload fields) become tasks.",
			schema: `{"type":"object","properties":{"assignment_id":{"type":"string"},"route":{"type":"object","properties":{"source":{"type":"string"},"kind":{"type":"string"},"match":{"type":"object"},"coalesce_field":{"type":"string"},"title":{"type":"string"},"objective":{"type":"string"},"tier":` + tierSchema + `},"required":["source","kind","title","objective"]}},"required":["assignment_id","route"]}`,
			check: func(ctx context.Context, args json.RawMessage) (string, error) {
				in, err := decode[struct {
					target
					Route RouteSpec `json:"route"`
				}](args)
				if err != nil {
					return "", err
				}
				if err := a.ordinary(ctx, in.AssignmentID); err != nil {
					return "", err
				}
				if in.Route.Source == "" || in.Route.Kind == "" || in.Route.Title == "" || in.Route.Objective == "" {
					return "", errors.New("a route needs source, kind, title and objective")
				}
				if !bare(in.Route.Source) || !bare(in.Route.Kind) || !bare(in.Route.CoalesceField) {
					return "", errors.New("a route source, kind or coalesce_field " + notBare)
				}
				if err := oneLine("a route title", in.Route.Title); err != nil {
					return "", err
				}
				if !policy.ValidTier(in.Route.Tier) {
					return "", fmt.Errorf("route tier %q is not one of fast, default, strong", in.Route.Tier)
				}
				if err := matchOneLine(in.Route.Match); err != nil {
					return "", err
				}
				_, err = a.Skills.Resolve(in.Route.Skills)
				return in.AssignmentID, err
			},
			describe: func(args json.RawMessage) (string, string) {
				var in struct {
					target
					Route RouteSpec `json:"route"`
				}
				_ = json.Unmarshal(args, &in) // check already validated these arguments; a description is best effort
				match, _ := json.Marshal(in.Route.Match)
				return "New route on " + a.nameOf(in.AssignmentID), a.modelOf(in.AssignmentID, in.Route.Tier) + fmt.Sprintf("On %s/%s events matching %s%s: %s\nInstruction (written by the agent): %s",
					quoted(in.Route.Source), quoted(in.Route.Kind), match, onTier(in.Route.Tier), quoted(in.Route.Title), quoted(in.Route.Objective))
			},
			apply: func(ctx context.Context, tx *sql.Tx, args json.RawMessage, _ string) (string, error) {
				var in struct {
					target
					Route RouteSpec `json:"route"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				return a.Scheduler.AddRouteTx(ctx, tx, scheduler.Route{AssignmentID: in.AssignmentID, Source: in.Route.Source, Kind: in.Route.Kind,
					Match: in.Route.Match, CoalesceField: in.Route.CoalesceField, Skills: in.Route.Skills, Title: in.Route.Title, Objective: in.Route.Objective, Tier: in.Route.Tier})
			}},
		&proposal{app: a, name: "propose_task",
			desc:   "Draft one extra task in an existing assignment, such as \"also check whether they charged me twice\".",
			schema: `{"type":"object","properties":{"assignment_id":{"type":"string"},"title":{"type":"string"},"objective":{"type":"string"}},"required":["assignment_id","title","objective"]}`,
			check: func(ctx context.Context, args json.RawMessage) (string, error) {
				in, err := decode[struct {
					target
					Title     string `json:"title"`
					Objective string `json:"objective"`
				}](args)
				if err != nil {
					return "", err
				}
				if in.Title == "" || in.Objective == "" {
					return "", errors.New("a task needs a title and an objective")
				}
				if err := oneLine("a task title", in.Title); err != nil {
					return "", err
				}
				return in.AssignmentID, a.ordinary(ctx, in.AssignmentID)
			},
			describe: func(args json.RawMessage) (string, string) {
				var in struct {
					target
					Title     string `json:"title"`
					Objective string `json:"objective"`
				}
				_ = json.Unmarshal(args, &in) // check already validated these arguments; a description is best effort
				return "New task in " + a.nameOf(in.AssignmentID) + ": " + quoted(in.Title),
					a.modelOf(in.AssignmentID) + "Instruction (written by the agent; it becomes the task's objective): " + quoted(in.Objective)
			},
			apply: func(ctx context.Context, tx *sql.Tx, args json.RawMessage, origin string) (string, error) {
				var in struct {
					target
					Title     string `json:"title"`
					Objective string `json:"objective"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				return a.Tasks.CreateTx(ctx, tx, tasks.NewTask{AssignmentID: in.AssignmentID, OriginKey: origin, Title: in.Title, Objective: in.Objective})
			}},
		&proposal{app: a, name: "propose_resume",
			desc:   "Ask the owner to resume a paused project or responsibility.",
			schema: `{"type":"object","properties":{"assignment_id":{"type":"string"}},"required":["assignment_id"]}`,
			check: func(ctx context.Context, args json.RawMessage) (string, error) {
				in, err := decode[target](args)
				if err != nil {
					return "", err
				}
				return in.AssignmentID, a.ordinary(ctx, in.AssignmentID)
			},
			describe: func(args json.RawMessage) (string, string) {
				var in target
				_ = json.Unmarshal(args, &in) // check already validated these arguments; a description is best effort
				return "Resume " + a.nameOf(in.AssignmentID), "Work on it starts again."
			},
			apply: func(ctx context.Context, tx *sql.Tx, args json.RawMessage, _ string) (string, error) {
				var in target
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				return in.AssignmentID, a.Assignments.ResumeTx(ctx, tx, in.AssignmentID, "owner")
			}},
		&proposal{app: a, name: "propose_profile",
			desc: "Draft a replacement for the owner profile, the owner's preferences for how you talk with them " +
				"(what to call them, time zone, how they like to be told things). Send the whole new profile, not a change.",
			schema: `{"type":"object","properties":{"profile":{"type":"string"}},"required":["profile"]}`,
			check: func(_ context.Context, args json.RawMessage) (string, error) {
				in, err := decode[profileDraft](args)
				if err != nil {
					return "", err
				}
				return "owner_profile", chat.CheckProfile(in.Profile)
			},
			describe: a.describeProfile,
			current:  profileUnchanged,
			apply: func(ctx context.Context, tx *sql.Tx, args json.RawMessage, _ string) (string, error) {
				var in profileDraft
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				return "owner_profile", chat.SetProfileTx(ctx, tx, a.Runner.Now(), in.Profile, "owner")
			}},
		&pauser{app: a},
	}
}

type profileDraft struct {
	Profile string `json:"profile"`
}

// describeProfile shows the profile now and after, each quoted on its own line after the
// lines code writes, so nothing in either can pass for a line of the card.
func (a *App) describeProfile(args json.RawMessage) (string, string) {
	var in profileDraft
	_ = json.Unmarshal(args, &in) // check already validated these arguments; a description is best effort
	now, err := chat.Profile(context.Background(), a.DB)
	if err != nil {
		now = "(could not be read)"
	}
	return "Owner profile", "Replaces your owner profile. Used from the next conversation on.\nNow: " + quoted(now) + "\nAfter: " + quoted(in.Profile)
}

// profileChangedSince reports whether the owner profile was set after an action was
// prepared, anchored as policyChangedSince is.
const profileChangedSince = `SELECT EXISTS (SELECT 1 FROM audit_log WHERE operation = 'owner_profile.updated'
	AND id > COALESCE((SELECT MIN(id) FROM audit_log WHERE object_id = ? AND operation = 'action.prepared'), 0))`

// profileUnchanged refuses an approved profile draft when the profile changed after the
// draft was made: approving replaces the whole profile, so it would undo a change the card
// never showed. It reads only through tx.
func profileUnchanged(ctx context.Context, tx *sql.Tx, actionID string, _ json.RawMessage) error {
	var changed bool
	if err := tx.QueryRowContext(ctx, profileChangedSince, actionID).Scan(&changed); err != nil {
		return fmt.Errorf("profile changes since action %s: %w", actionID, err)
	}
	if changed {
		return errors.New("the owner profile changed after this draft was written, so its card no longer shows what approving would change. " +
			"Nothing was applied. Draft the change again from the current profile")
	}
	return nil
}

// modelToday is the card line that says where work under a policy would run now, ending
// in a line break; empty when no model is configured. tiers are the tiers that parts of
// the job ask for themselves (a schedule, a route, an obligation): each wins over the
// policy's tier for the tasks it makes, so each model they resolve to is named. Only a
// job whose every model is local is said to run on this machine, and only one that is
// local-only is said to keep its data here.
func (a *App) modelToday(p policy.Policy, tiers ...string) string {
	if a.Runner.ModelID == "" {
		return ""
	}
	ctx := context.Background()
	res, err := a.Runner.Preview(ctx, p, "")
	if err != nil {
		return "Model today: none allowed by its models policy\n"
	}
	where := func(model string) string {
		if a.Runner.IsLocal(model) {
			return ", on this machine"
		}
		return ", in the cloud: its content goes to " + strings.SplitN(model, "/", 2)[0]
	}
	line := "Model today: " + res.Model + where(res.Model)
	models := []string{res.Model}
	for _, tier := range tiers {
		// A tier the policy forbids, or that a preference outranks, resolves to another
		// model, and the card names the model that would run; one that resolves to none
		// at all is refused when its task starts.
		r, err := a.Runner.Preview(ctx, p, tier)
		if tier == "" || err != nil || slices.Contains(models, r.Model) {
			continue
		}
		models = append(models, r.Model)
		line += fmt.Sprintf("; %s for the %s tier%s", r.Model, tier, where(r.Model))
	}
	line += "."
	switch {
	case slices.ContainsFunc(models, func(m string) bool { return !a.Runner.IsLocal(m) }):
	case p.Models.LocalOnly:
		line += " This job keeps its data on this machine."
	default:
		line += " This job is not local-only: cloud conversations can read its tasks, and it may move to a cloud model."
	}
	return line + "\n"
}

// modelOf is modelToday for the assignment a draft adds work to, with the tier the drafted
// schedule or route asks for; empty when the assignment cannot be read, which check has
// already refused. A card's text starts with it: a line code wrote comes before any text
// the drafting model wrote, which could otherwise imitate it.
func (a *App) modelOf(id string, tiers ...string) string {
	got, err := a.Assignments.Get(context.Background(), id)
	if err != nil {
		return ""
	}
	return a.modelToday(got.Policy, tiers...)
}

// tierSchema is the schema of a tier a drafted schedule or route may ask for.
const tierSchema = `{"type":"string","enum":["fast","default","strong"]}`

// onTier names the tier a drafted schedule or route asks for, on its card line. It is a
// request: the Model today line names the model it resolves to.
func onTier(tier string) string {
	if tier == "" {
		return ""
	}
	return " (asks for the " + tier + " tier)"
}

func (a *App) nameOf(id string) string {
	got, err := a.Assignments.Get(context.Background(), id)
	if err != nil {
		return id
	}
	return fmt.Sprintf("%s (%s)", quoted(got.Name), id)
}

// checkSpec fails a draft that would fail later, so the model can fix it before the owner
// is asked: the spec and its policy are valid, every tool and skill it names exists, and it
// has a budget.
func (a *App) checkSpec(s Spec) error {
	if err := s.validate(); err != nil {
		return err
	}
	if s.Kind != assignments.KindProject && s.Kind != assignments.KindResponsibility {
		return errors.New(`kind must be "project" or "responsibility"`)
	}
	if err := a.checkPolicy(s.Policy); err != nil {
		return err
	}
	for _, names := range s.skillNames() {
		if _, err := a.Skills.Resolve(names); err != nil {
			return err
		}
	}
	if s.Kind == assignments.KindResponsibility {
		if s.Policy.Limits.BudgetPeriod.Duration <= 0 {
			return errors.New("a responsibility needs limits.budget_period, such as \"720h\"")
		}
		if s.Notifications == nil {
			return errors.New("a responsibility needs notifications: {min_severity, dedup_window, max_per_day}")
		}
		if err := s.Notifications.Validate(); err != nil {
			return err
		}
	}
	if s.Kind == assignments.KindProject && len(s.Completion.Criteria) == 0 {
		return errors.New("a project needs at least one completion criterion")
	}
	return nil
}

func (a *App) checkPolicy(p policy.Policy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	// A card prints resources, model ids and rate-limit keys as written, so one holding a
	// line break could write lines of its own onto the card, and one holding a bidi control
	// or extra spaces could change how its line reads.
	for _, name := range sortedTools(p) {
		if !all(p.Tools[name].Resources, bare) {
			return fmt.Errorf("tool rule %q: a resource %s", name, notBare)
		}
	}
	if !all(p.Models.Allowed, bare) {
		return errors.New("models.allowed: a model id " + notBare)
	}
	if !all(p.Models.Prefer, bare) {
		return errors.New("models.prefer: a model id " + notBare)
	}
	for name := range p.Limits.ToolRates {
		if !bare(name) {
			return errors.New("tool_rate_limits: a tool name " + notBare)
		}
	}
	if p.Limits.MaxLLMSpendUSD <= 0 {
		return errors.New("limits.max_llm_spend_usd is required")
	}
	for name := range p.Tools {
		tool, ok := a.Runner.Tools[name]
		if !ok {
			return fmt.Errorf("no tool named %q; list_tools shows the real names", name)
		}
		if !tools.Permits(tool, "") {
			return fmt.Errorf("tool %q is only for the conversation itself", name)
		}
	}
	return a.ownerOnly(p)
}

const (
	notOneLine = "cannot contain a line break, control character or bidi control"
	notBare    = notOneLine + ", invisible format character, or any space other than one ordinary space between words"
)

// quoted is s in double quotes for a card, on one line: quotes, backslashes and every rune
// tools.LineBreaker matches are escaped, and every other rune, such as a zero-width non-joiner in
// Persian or a no-break space, is written as is, so text in any script stays readable.
func quoted(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case tools.LineBreaker(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// bare reports whether a string can be printed unquoted, as an identifier, and read as what
// it is: one line, with no invisible format character (a zero-width space, a joiner, a
// direction mark) and single ASCII spaces between words and none at either end. It is
// compared byte for byte, so an invisible rune would make a look-alike.
func bare(s string) bool {
	return !tools.BreaksLine(s) && !strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) &&
		s == strings.Join(strings.Fields(s), " ")
}

func all(items []string, ok func(string) bool) bool {
	return !slices.ContainsFunc(items, func(s string) bool { return !ok(s) })
}

// matchOneLine refuses a route match key or value that tools.BreaksLine: the card prints the
// match on a line code writes. Keys are checked in order, so the error is stable.
func matchOneLine(match map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(match)) {
		if tools.BreaksLine(k) || tools.BreaksLine(match[k]) {
			return fmt.Errorf("route match %s: a key or value %s", quoted(k), notOneLine)
		}
	}
	return nil
}

// oneLine refuses a one-line field that tools.BreaksLine.
func oneLine(field, s string) error {
	if tools.BreaksLine(s) {
		return fmt.Errorf("%s %s", field, notOneLine)
	}
	return nil
}

// checkPolicy refuses what the policy package cannot judge alone: an owner-confirmed tool
// allowed outright, and a preferred model that is not configured (when this process knows
// the configured models).
func (a *App) checkStored(p policy.Policy) error {
	if err := a.ownerOnly(p); err != nil {
		return err
	}
	if a.Runner.ModelID == "" {
		return nil
	}
	for _, m := range p.Models.Prefer {
		if _, err := a.Runner.Choice(m); err != nil {
			return fmt.Errorf("models.prefer: %w", err)
		}
	}
	return nil
}

// ownerOnly refuses a policy that would let an owner-confirmed tool run without approval.
func (a *App) ownerOnly(p policy.Policy) error {
	for name, rule := range p.Tools {
		if tools.NeedsOwner(a.Runner.Tools[name]) && (rule.Mode == policy.Allow || rule.Otherwise == policy.Allow) {
			return fmt.Errorf("%q always needs the owner's approval; its rule cannot be allow", name)
		}
	}
	return nil
}

// specTiers are the tiers a job's schedules, routes and obligations ask for, in that order.
func specTiers(s Spec) []string {
	var tiers []string
	for _, sc := range s.Schedules {
		tiers = append(tiers, sc.Tier)
	}
	for _, r := range s.Routes {
		tiers = append(tiers, r.Tier)
	}
	for _, o := range s.Obligations {
		tiers = append(tiers, o.Tier)
	}
	return tiers
}

func (a *App) describeAssignment(args json.RawMessage) (string, string) {
	in, _ := decodeAssignment(args)
	s := in.Spec
	var b strings.Builder
	// Every line code writes comes first, before any text the drafting model wrote.
	b.WriteString(a.modelToday(s.Policy, specTiers(s)...))
	free, ask := rules(s.Policy)
	fmt.Fprintf(&b, "May do without asking: %s\n", list(free))
	fmt.Fprintf(&b, "Needs your approval: %s\n", list(ask))
	period := "in total"
	if p := s.Policy.Limits.BudgetPeriod.Duration; p > 0 {
		period = "per " + shortDuration(p)
	}
	fmt.Fprintf(&b, "Budget: $%.2f %s\n", s.Policy.Limits.MaxLLMSpendUSD, period)
	for _, w := range a.proposalWarnings(s, in.FirstTask != nil) {
		fmt.Fprintf(&b, "Warning: %s\n", w)
	}
	// Then the lines holding text the drafting model wrote, each piece of it quoted, so a
	// line break in it cannot start a line of its own.
	fmt.Fprintf(&b, "Objective: %s\n", quoted(s.Objective))
	if s.Kind == assignments.KindProject {
		var done []string
		for _, c := range s.Completion.Criteria {
			how := "you confirm it"
			if c.Event != nil {
				how = "a " + quoted(c.Event.Source) + "/" + quoted(c.Event.Kind) + " event shows it"
			}
			done = append(done, quoted(c.Description)+" ("+how+")")
		}
		fmt.Fprintf(&b, "Done when: %s\n", list(done))
	} else {
		b.WriteString("Done when: never; a responsibility runs until you revoke it\n")
	}
	var runs []string
	if in.FirstTask != nil {
		runs = append(runs, "now: "+quoted(in.FirstTask.Title))
	} else if s.Kind == assignments.KindProject {
		runs = append(runs, "now: start on the objective")
	}
	for _, sc := range s.Schedules {
		runs = append(runs, "every "+shortDuration(sc.Every.Duration)+": "+quoted(sc.Title))
	}
	for _, r := range s.Routes {
		runs = append(runs, "on "+quoted(r.Source)+"/"+quoted(r.Kind)+": "+quoted(r.Title))
	}
	fmt.Fprintf(&b, "Runs: %s\n", list(runs))
	for _, o := range s.Obligations {
		fmt.Fprintf(&b, "Must happen every %s: %s; if missed: %s\n", shortDuration(o.Every.Duration), quoted(o.Description),
			quoted(cmp.Or(o.OnMiss, watchdog.OnMissTask)))
	}
	if in.FirstTask != nil {
		fmt.Fprintf(&b, "First task instruction (written by the agent): %s\n", quoted(in.FirstTask.Objective))
	}
	return fmt.Sprintf("New %s %s", s.Kind, quoted(s.Name)), strings.TrimSpace(b.String())
}

// ownerOnlyTools only ever reach the owner, so allowing them without approval widens nothing.
var ownerOnlyTools = map[string]bool{"notify": true, "ask_owner": true}

func (a *App) proposalWarnings(s Spec, firstTask bool) []string {
	warnings := a.PolicyWarnings(s.Policy)
	for _, name := range sortedTools(s.Policy) {
		rule := s.Policy.Tools[name]
		if tool, ok := a.Runner.Tools[name]; ok && tool.Effect() == tools.EffectWrite && !ownerOnlyTools[name] &&
			(rule.Mode == policy.Allow || otherwise(rule) == policy.Allow) {
			warnings = append(warnings, fmt.Sprintf("%s can act without asking you", name))
		}
		for _, res := range rule.Resources {
			if script := mixedScript(res); script != "" {
				warnings = append(warnings, fmt.Sprintf("the rule for %q names %s, which mixes Latin and %s letters in one part; it may imitate another name",
					name, quoted(res), script))
			}
		}
	}
	if len(s.Policy.Tools) == 0 {
		warnings = append(warnings, "it has no tools, so it can only think and reply; it cannot read, send or tell you anything")
	} else if _, ok := s.Policy.Tools["notify"]; !ok {
		warnings = append(warnings, "it has no notify rule, so it cannot tell you anything")
	}
	if s.Policy.Limits.MaxLLMSpendUSD > ProposalCeilingUSD {
		warnings = append(warnings, fmt.Sprintf("budget is above your $%d ceiling for proposals", ProposalCeilingUSD))
	}
	if len(s.Schedules) == 0 && len(s.Routes) == 0 && !firstTask && s.Kind == assignments.KindResponsibility {
		warnings = append(warnings, "no schedule, route or first task: it would sit idle")
	}
	manual := 0
	for _, c := range s.Completion.Criteria {
		if c.Event == nil {
			manual++
		}
	}
	if manual > 0 && manual == len(s.Completion.Criteria) {
		warnings = append(warnings, "every completion criterion needs your confirm; nothing will finish it on its own")
	}
	return warnings
}

// mixedScript names the script a part of s mixes with Latin letters, as a look-alike name
// does, with spaces for underscores; it is "" when no part does. Han, Hiragana, Katakana, Hangul
// and Bopomofo are written together with Latin, so mixing them is ordinary (based on Unicode's
// "highly restrictive" profile, but looser: any mix of these five passes).
func mixedScript(s string) string {
	parts := strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsMark(r) })
	for _, part := range parts {
		latin, other := false, ""
		for _, r := range part {
			switch script := scriptOf(r); script {
			case "Latin":
				latin = true
			case "", "Han", "Hiragana", "Katakana", "Hangul", "Bopomofo":
			default:
				other = cmp.Or(other, script)
			}
		}
		if latin && other != "" {
			return strings.ReplaceAll(other, "_", " ")
		}
	}
	return ""
}

// scriptOf is the name of r's script, or "" for Common and Inherited runes such as digits and
// combining marks, which belong to no one script; a rune is in at most one other script.
func scriptOf(r rune) string {
	for name, table := range unicode.Scripts {
		if name != "Common" && name != "Inherited" && unicode.Is(table, r) {
			return name
		}
	}
	return ""
}

func (a *App) describePolicy(args json.RawMessage) (string, string) {
	var in struct {
		target
		Policy policy.Policy `json:"policy"`
	}
	_ = json.Unmarshal(args, &in) // check already validated these arguments; a description is best effort
	current, err := a.Assignments.Get(context.Background(), in.AssignmentID)
	if err != nil {
		return "New policy for " + in.AssignmentID, "(assignment not found)"
	}
	var b strings.Builder
	if len(modelChanges(current.Policy.Models, in.Policy.Models)) > 0 {
		// A preference can move the job to a cloud model; code says so before any change
		// line, with the model of each tier the job's own schedules, routes and obligations
		// ask for.
		stored, err := a.Export(context.Background(), in.AssignmentID)
		if err != nil {
			b.WriteString("Model today: unknown; the job's schedules and routes could not be read\n")
		} else {
			b.WriteString(a.modelToday(in.Policy, specTiers(stored)...))
		}
	}
	for _, line := range policyChanges(current.Policy, in.Policy) {
		b.WriteString(line + "\n")
	}
	if b.Len() == 0 {
		b.WriteString("No change to tools, budget or model limits.")
	}
	return "New policy for " + quoted(current.Name), strings.TrimSpace(b.String())
}

// PolicyChanges is what setting p on an assignment would change, as a policy card shows it.
func (a *App) PolicyChanges(ctx context.Context, id string, p policy.Policy) ([]string, error) {
	current, err := a.Assignments.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("policy of %s: %w", id, err)
	}
	return policyChanges(current.Policy, p), nil
}

const (
	widens   = "WIDENS  "
	unmarked = "        "
)

// policyChanges is one line per field that differs, model lines first, then budget lines,
// then tool rules. A line is marked when the change lets the job do or spend more.
func policyChanges(before, after policy.Policy) []string {
	lines := modelChanges(before.Models, after.Models)
	mark := func(wider bool) string {
		if wider {
			return widens
		}
		return unmarked
	}
	if b, a := before.Limits.MaxLLMSpendUSD, after.Limits.MaxLLMSpendUSD; b != a {
		// A budget of 0 is no limit at all.
		lines = append(lines, fmt.Sprintf("%s~ budget: %s -> %s", mark(b > 0 && (a <= 0 || a > b)), usd(b), usd(a)))
	}
	// A budget that resets more often lets the job spend more; one that never resets less.
	if b, a := before.Limits.BudgetPeriod.Duration, after.Limits.BudgetPeriod.Duration; b != a {
		lines = append(lines, fmt.Sprintf("%s~ budget period: %s -> %s", mark(a > 0 && (b == 0 || a < b)), period(b), period(a)))
	}
	for _, n := range sortedKeys(before.Limits.ToolRates, after.Limits.ToolRates) {
		b, had := before.Limits.ToolRates[n]
		a, has := after.Limits.ToolRates[n]
		switch {
		case !had:
			lines = append(lines, fmt.Sprintf("%s+ rate limit %s: %s", unmarked, n, rate(a)))
		case !has:
			lines = append(lines, fmt.Sprintf("%s- rate limit %s (removed)", widens, n))
		case b != a:
			lines = append(lines, fmt.Sprintf("%s~ rate limit %s: %s -> %s", mark(a.Max > b.Max || a.Per.Duration < b.Per.Duration), n, rate(b), rate(a)))
		}
	}
	rank := map[policy.Mode]int{policy.Deny: 0, policy.RequireApproval: 1, policy.Allow: 2}
	for _, n := range sortedKeys(before.Tools, after.Tools) {
		b, had := before.Tools[n]
		a, has := after.Tools[n]
		switch {
		case !had:
			lines = append(lines, fmt.Sprintf("%s+ %s: %s%s", widens, n, a.Mode, resources(a)))
		case !has:
			lines = append(lines, fmt.Sprintf("%s- %s (removed)", unmarked, n))
		case b.Mode != a.Mode || !slices.Equal(b.Resources, a.Resources) || b.Otherwise != a.Otherwise:
			// Every resource either list names, and one stand-in for any other resource
			// ("\x00", which a resource cannot be: bare refuses it).
			wider := slices.ContainsFunc(append(slices.Concat(b.Resources, a.Resources), "\x00"), func(r string) bool {
				return rank[effective(a, r)] > rank[effective(b, r)]
			})
			lines = append(lines, fmt.Sprintf("%s~ %s: %s%s -> %s%s", mark(wider), n, b.Mode, resources(b), a.Mode, resources(a)))
		}
	}
	return lines
}

// effective is the mode a rule gives a resource, as policy.Evaluate decides it: the rule's
// mode when it names no resources or names this one, otherwise its otherwise mode; no mode
// is deny.
func effective(r policy.Rule, resource string) policy.Mode {
	mode := r.Mode
	if len(r.Resources) > 0 && !slices.Contains(r.Resources, resource) {
		mode = r.Otherwise
	}
	if mode == "" {
		return policy.Deny
	}
	return mode
}

func sortedKeys[V any](maps ...map[string]V) []string {
	var keys []string
	for _, m := range maps {
		for k := range m {
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

func usd(v float64) string {
	if v <= 0 {
		return "no limit"
	}
	return fmt.Sprintf("$%.2f", v)
}

func period(d time.Duration) string {
	if d == 0 {
		return "none"
	}
	return shortDuration(d)
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func rate(r policy.RateLimit) string {
	return fmt.Sprintf("%d per %s", r.Max, shortDuration(r.Per.Duration))
}

// policyChangedSince reads an assignment's name and whether its policy was set after an
// action was prepared. The anchor is the action's action.prepared audit entry because the
// gateway writes it when the draft arrives and the card is described after it, so every
// policy the card could have been compared with was set before that entry. With no such
// entry the anchor is 0 and any policy change the assignment ever had refuses the draft.
const policyChangedSince = `SELECT COALESCE((SELECT name FROM assignments WHERE id = ?), ''), EXISTS (SELECT 1 FROM audit_log
	WHERE assignment_id = ? AND operation IN ('project.policy_updated', 'responsibility.policy_updated')
	  AND id > COALESCE((SELECT MIN(id) FROM audit_log WHERE object_id = ? AND operation = 'action.prepared'), 0))`

// policyUnchanged refuses an approved policy draft when the assignment's policy changed
// after the draft was made: the card compared the draft with the earlier policy, and
// approving applies the whole drafted policy, so it would undo a change the card never
// showed. It reads only through tx: the database has one connection, held by tx.
func (a *App) policyUnchanged(ctx context.Context, tx *sql.Tx, actionID string, args json.RawMessage) error {
	var in target
	if err := json.Unmarshal(args, &in); err != nil {
		return err
	}
	var name string
	var changed bool
	if err := tx.QueryRowContext(ctx, policyChangedSince, in.AssignmentID, in.AssignmentID, actionID).Scan(&name, &changed); err != nil {
		return fmt.Errorf("policy changes of %s since action %s: %w", in.AssignmentID, actionID, err)
	}
	if changed {
		return fmt.Errorf("the policy of %q changed after this draft was written, so its card no longer shows what approving would change. Nothing was applied. Draft the change again from the current policy", name)
	}
	return nil
}

// modelChanges is the card's lines for a change to where an assignment's data may go:
// local_only and the allowed models. A change that lets it reach more models is marked.
func modelChanges(before, after policy.ModelPolicy) []string {
	var lines []string
	switch {
	case before.LocalOnly && !after.LocalOnly:
		lines = append(lines, "WIDENS  ~ models: local only -> not local only",
			"          Its data may then go to a cloud model. If no other job is local only, conversations that stay on local models can move to a cloud model, with their earlier messages.")
	case !before.LocalOnly && after.LocalOnly:
		lines = append(lines, "        ~ models: not local only -> local only")
	}
	if strings.Join(before.Allowed, ",") != strings.Join(after.Allowed, ",") {
		mark := "        "
		if len(before.Allowed) > 0 && (len(after.Allowed) == 0 || slices.ContainsFunc(after.Allowed, func(id string) bool {
			return !slices.Contains(before.Allowed, id)
		})) {
			mark = "WIDENS  "
		}
		lines = append(lines, fmt.Sprintf("%s~ models allowed: %s -> %s", mark, modelList(before.Allowed), modelList(after.Allowed)))
	}
	// A preference chooses within the limits above and cannot widen them (invariant 29).
	if !slices.Equal(before.Prefer, after.Prefer) {
		lines = append(lines, fmt.Sprintf("%s~ models preferred: %s -> %s", unmarked, orNone(strings.Join(before.Prefer, ", ")), orNone(strings.Join(after.Prefer, ", "))))
	}
	if before.Tier != after.Tier {
		lines = append(lines, fmt.Sprintf("%s~ models tier: %s -> %s", unmarked, orNone(before.Tier), orNone(after.Tier)))
	}
	return lines
}

func modelList(ids []string) string {
	if len(ids) == 0 {
		return "any configured model"
	}
	return strings.Join(ids, ", ")
}

func resources(r policy.Rule) string {
	if len(r.Resources) == 0 {
		return ""
	}
	quotedResources := make([]string, len(r.Resources))
	for i, res := range r.Resources {
		quotedResources[i] = quoted(res)
	}
	out := " for " + strings.Join(quotedResources, ", ")
	if r.Otherwise != "" {
		out += " (otherwise " + string(r.Otherwise) + ")"
	}
	return out
}

func rules(p policy.Policy) (free, ask []string) {
	for _, name := range sortedTools(p) {
		r := p.Tools[name]
		// A rule with a resource list says its own mode, or allow, approval and deny for
		// the named resources would read the same.
		entry := name
		if len(r.Resources) > 0 {
			entry += ": " + string(r.Mode) + resources(r)
		}
		switch {
		case r.Mode == policy.Allow || otherwise(r) == policy.Allow:
			free = append(free, entry)
		case r.Mode == policy.RequireApproval || otherwise(r) == policy.RequireApproval:
			ask = append(ask, entry)
		}
	}
	return free, ask
}

// otherwise is the mode a rule gives resources outside its list; a rule with no list has
// none, as policy.Evaluate applies its own mode to every resource.
func otherwise(r policy.Rule) policy.Mode {
	if len(r.Resources) == 0 {
		return ""
	}
	return r.Otherwise
}

func sortedTools(p policy.Policy) []string {
	names := make([]string, 0, len(p.Tools))
	for n := range p.Tools {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func list(items []string) string {
	if len(items) == 0 {
		return "nothing"
	}
	return strings.Join(items, "; ")
}

// EditProposal applies an owner-edited version of a pending proposal: the old approval is
// rejected as superseded and the owner's version takes effect, as `agentd create` or
// `agentd policy` would. No model is involved.
func (a *App) EditProposal(ctx context.Context, approvalID string, args json.RawMessage, by string) (string, error) {
	var toolName, actionID, status string
	if err := a.DB.QueryRowContext(ctx, `SELECT a.tool_name, a.id, ap.status FROM approvals ap JOIN actions a ON a.id = ap.action_id
		WHERE ap.id = ?`, approvalID).Scan(&toolName, &actionID, &status); err != nil {
		return "", err
	}
	p, ok := a.Runner.Tools[toolName].(*proposal)
	if !ok {
		return "", fmt.Errorf("%s is not a proposal", approvalID)
	}
	if status != "pending" {
		return "", fmt.Errorf("proposal %s is %s", approvalID, status)
	}
	if !json.Valid(args) && p.name == "propose_assignment" {
		spec, err := ParseMarkdown(args)
		if err != nil {
			return "", err
		}
		var old assignmentProposal
		var current string
		if err := a.DB.QueryRowContext(ctx, `SELECT arguments_json FROM actions WHERE id = ?`, actionID).Scan(&current); err != nil {
			return "", err
		}
		old, _ = decodeAssignment(json.RawMessage(current))
		args, _ = json.Marshal(assignmentProposal{Spec: spec, FirstTask: old.FirstTask})
	}
	if _, err := p.check(ctx, args); err != nil {
		return "", err
	}
	// What an edited policy changes is read before it applies, and said as a card says it.
	var changes []string
	if p.name == "propose_policy" {
		in, err := decode[struct {
			target
			Policy policy.Policy `json:"policy"`
		}](args)
		if err != nil {
			return "", err
		}
		if changes, err = a.PolicyChanges(ctx, in.AssignmentID, in.Policy); err != nil {
			return "", err
		}
	}
	if err := a.Gateway.Decide(ctx, approvalID, false, by); err != nil {
		return "", err
	}
	if err := logs.Record(ctx, a.DB, a.Runner.Now(), "", by, "chat.proposal_superseded", approvalID,
		map[string]string{"action_id": actionID}); err != nil {
		return "", err
	}
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	id, err := p.apply(ctx, tx, args, "edit:"+approvalID)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if p.name == "propose_assignment" {
		return "Created " + a.nameOf(id) + " from your edited version.", nil
	}
	return strings.Join(append([]string{"Applied your edited " + strings.TrimPrefix(p.name, "propose_") + "."}, changes...), "\n"), nil
}
