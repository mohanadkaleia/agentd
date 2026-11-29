package assignments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"agentd/internal/audit"
	"agentd/internal/ids"
	"agentd/internal/policy"
)

type Kind string

const (
	KindProject        Kind = "project"
	KindResponsibility Kind = "responsibility"
)

const (
	Active    = "active"
	Paused    = "paused"
	Completed = "completed"
	Cancelled = "cancelled"
	Revoked   = "revoked"
)

const (
	PausedByUser   = "user"
	PausedByBudget = "budget"
)

var (
	ErrNotFound   = errors.New("assignment not found")
	ErrWrongKind  = errors.New("operation does not apply to this kind of assignment")
	ErrNotPaused  = errors.New("assignment is not paused")
	ErrTerminated = errors.New("assignment is not in a state that allows this")
	ErrInvalid    = errors.New("invalid assignment")
	ErrBuiltin    = errors.New("a built-in assignment cannot be completed, cancelled or revoked")
)

type Severity string

const (
	SeverityInfo      Severity = "info"
	SeverityAttention Severity = "attention"
	SeverityAction    Severity = "action"
)

func (s Severity) Rank() int {
	switch s {
	case SeverityInfo:
		return 1
	case SeverityAttention:
		return 2
	case SeverityAction:
		return 3
	}
	return 0
}

type Completion struct {
	Criteria []Criterion `json:"criteria,omitempty"`
}

type Criterion struct {
	ID          string         `json:"id"`
	Description string         `json:"description"`
	Event       *EventEvidence `json:"event,omitempty"`
}

type EventEvidence struct {
	Source string            `json:"source"`
	Kind   string            `json:"kind"`
	Match  map[string]string `json:"match,omitempty"`
}

func (c *Criterion) UnmarshalJSON(b []byte) error {
	var text string
	if json.Unmarshal(b, &text) == nil {
		*c = Criterion{Description: text}
		return nil
	}
	type plain Criterion
	return json.Unmarshal(b, (*plain)(c))
}

func (c *Completion) normalize() error {
	seen := map[string]bool{}
	for i := range c.Criteria {
		cr := &c.Criteria[i]
		if cr.ID == "" {
			cr.ID = fmt.Sprint(i + 1)
		}
		if seen[cr.ID] {
			return fmt.Errorf("%w: duplicate completion criterion id %q", ErrInvalid, cr.ID)
		}
		seen[cr.ID] = true
		if strings.TrimSpace(cr.Description) == "" {
			return fmt.Errorf("%w: completion criterion %q needs a description", ErrInvalid, cr.ID)
		}
		if cr.Event != nil && (cr.Event.Source == "" || cr.Event.Kind == "") {
			return fmt.Errorf("%w: completion criterion %q: event evidence needs a source and kind", ErrInvalid, cr.ID)
		}
	}
	return nil
}

type NotificationPolicy struct {
	MinSeverity Severity        `json:"min_severity"`
	DedupWindow policy.Duration `json:"dedup_window"`
	MaxPerDay   int             `json:"max_per_day"`
}

func (n NotificationPolicy) Validate() error {
	if n.MinSeverity.Rank() == 0 {
		return fmt.Errorf("%w: notification min_severity must be info, attention or action", ErrInvalid)
	}
	if n.DedupWindow.Duration <= 0 {
		return fmt.Errorf("%w: notification dedup_window must be positive", ErrInvalid)
	}
	if n.MaxPerDay <= 0 {
		return fmt.Errorf("%w: notification max_per_day must be positive", ErrInvalid)
	}
	return nil
}

type Assignment struct {
	ID            string
	Kind          Kind
	Name          string
	Objective     string
	Status        string
	StatusReason  string
	PausedBy      string
	PolicyVersion int64
	Policy        policy.Policy
	Completion    *Completion
	Notifications *NotificationPolicy
	State         json.RawMessage
	Builtin       string
}

type NewProject struct {
	Name       string
	Objective  string
	Policy     policy.Policy
	Completion Completion
}

type NewResponsibility struct {
	Name          string
	Objective     string
	Policy        policy.Policy
	Notifications NotificationPolicy
}

type Store struct {
	DB  *sql.DB
	Now func() time.Time
	// Check, when set, vets every policy an assignment is created with or given, for rules
	// the policy package cannot judge alone (such as tools whose decision is fixed in code).
	Check func(policy.Policy) error
}

func (s *Store) validate(p policy.Policy) error {
	if err := p.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if s.Check != nil {
		if err := s.Check(p); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
	}
	return nil
}

func (s *Store) CreateProject(ctx context.Context, p NewProject) (string, error) {
	return s.inTx(ctx, func(tx *sql.Tx) (string, error) { return s.CreateProjectTx(ctx, tx, p) })
}

func (s *Store) CreateProjectTx(ctx context.Context, tx *sql.Tx, p NewProject) (string, error) {
	if err := p.Completion.normalize(); err != nil {
		return "", err
	}
	completion, err := json.Marshal(p.Completion)
	if err != nil {
		return "", err
	}
	return s.createTx(ctx, tx, KindProject, p.Name, p.Objective, p.Policy, string(completion), nil, "")
}

func (s *Store) CreateResponsibility(ctx context.Context, r NewResponsibility) (string, error) {
	return s.inTx(ctx, func(tx *sql.Tx) (string, error) { return s.CreateResponsibilityTx(ctx, tx, r) })
}

func (s *Store) CreateResponsibilityTx(ctx context.Context, tx *sql.Tx, r NewResponsibility) (string, error) {
	if err := validateResponsibilityPolicy(r.Policy); err != nil {
		return "", err
	}
	if err := r.Notifications.Validate(); err != nil {
		return "", err
	}
	notifications, err := json.Marshal(r.Notifications)
	if err != nil {
		return "", err
	}
	return s.createTx(ctx, tx, KindResponsibility, r.Name, r.Objective, r.Policy, nil, string(notifications), "")
}

func (s *Store) inTx(ctx context.Context, f func(*sql.Tx) (string, error)) (string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	id, err := f(tx)
	if err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// EnsureBuiltin creates the built-in responsibility with this key once and returns its id.
// Later calls return the existing assignment unchanged, so the owner's policy edits stay.
func (s *Store) EnsureBuiltin(ctx context.Context, key string, r NewResponsibility) (string, error) {
	if err := validateResponsibilityPolicy(r.Policy); err != nil {
		return "", err
	}
	if err := r.Notifications.Validate(); err != nil {
		return "", err
	}
	notifications, err := json.Marshal(r.Notifications)
	if err != nil {
		return "", err
	}
	return s.inTx(ctx, func(tx *sql.Tx) (string, error) {
		return s.createTx(ctx, tx, KindResponsibility, r.Name, r.Objective, r.Policy, nil, string(notifications), key)
	})
}

func validateResponsibilityPolicy(p policy.Policy) error {
	if p.Limits.MaxLLMSpendUSD <= 0 || p.Limits.BudgetPeriod.Duration <= 0 {
		return fmt.Errorf("%w: a responsibility needs limits.max_llm_spend_usd and limits.budget_period", ErrInvalid)
	}
	return nil
}

func (s *Store) createTx(ctx context.Context, tx *sql.Tx, kind Kind, name, objective string, p policy.Policy, completion, notifications any, builtin string) (string, error) {
	if err := s.validate(p); err != nil {
		return "", err
	}
	body, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	id := ids.New(map[Kind]string{KindProject: "prj", KindResponsibility: "rsp"}[kind])
	now := s.Now()
	res, err := tx.ExecContext(ctx, `INSERT INTO assignments (id, kind, name, objective, status, policy_json,
		completion_json, notification_json, builtin, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'active', ?, ?, ?, NULLIF(?, ''), ?, ?)
		ON CONFLICT (builtin) WHERE builtin IS NOT NULL DO NOTHING`,
		id, kind, name, objective, string(body), completion, notifications, builtin, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return id, tx.QueryRowContext(ctx, `SELECT id FROM assignments WHERE builtin = ?`, builtin).Scan(&id)
	}
	if err := audit.Record(ctx, tx, now, id, "user", string(kind)+".created", id, map[string]string{"name": name}); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) Get(ctx context.Context, id string) (Assignment, error) {
	var a Assignment
	var policyJSON, state string
	var reason, pausedBy, completion, notifications, builtin sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT id, kind, name, objective, status, status_reason, paused_by,
		policy_version, policy_json, completion_json, notification_json, state_json, builtin
		FROM assignments WHERE id = ?`, id).
		Scan(&a.ID, &a.Kind, &a.Name, &a.Objective, &a.Status, &reason, &pausedBy,
			&a.PolicyVersion, &policyJSON, &completion, &notifications, &state, &builtin)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	a.StatusReason, a.PausedBy, a.State, a.Builtin = reason.String, pausedBy.String, json.RawMessage(state), builtin.String
	if completion.Valid {
		a.Completion = &Completion{}
		if err := json.Unmarshal([]byte(completion.String), a.Completion); err != nil {
			return a, err
		}
		if err := a.Completion.normalize(); err != nil {
			return a, err
		}
	}
	if notifications.Valid {
		a.Notifications = &NotificationPolicy{}
		if err := json.Unmarshal([]byte(notifications.String), a.Notifications); err != nil {
			return a, err
		}
	}
	return a, json.Unmarshal([]byte(policyJSON), &a.Policy)
}

func (s *Store) Pause(ctx context.Context, id, by, reason, actor string) error {
	guard := `status = 'active'`
	if by == PausedByUser {
		guard = `status IN ('active', 'paused')`
	}
	return s.transition(ctx, id, actor, "paused", guard,
		`status = 'paused', paused_by = ?, status_reason = NULLIF(?, '')`, by, reason)
}

func (s *Store) ResumeBudgetPause(ctx context.Context, id, actor string) error {
	return s.transition(ctx, id, actor, "resumed", `status = 'paused' AND paused_by = 'budget'`,
		`status = 'active', paused_by = NULL, status_reason = NULL`)
}

func (s *Store) Resume(ctx context.Context, id, actor string) error {
	return s.withTx(ctx, func(tx *sql.Tx) error { return s.ResumeTx(ctx, tx, id, actor) })
}

func (s *Store) ResumeTx(ctx context.Context, tx *sql.Tx, id, actor string) error {
	err := s.transitionTx(ctx, tx, id, actor, "resumed", `status = 'paused'`,
		`status = 'active', paused_by = NULL, status_reason = NULL`)
	if errors.Is(err, ErrTerminated) {
		return ErrNotPaused
	}
	return err
}

func (s *Store) withTx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Complete(ctx context.Context, id, actor string) error {
	return s.end(ctx, id, actor, KindProject, Completed)
}

func (s *Store) Cancel(ctx context.Context, id, actor string) error {
	return s.end(ctx, id, actor, KindProject, Cancelled)
}

func (s *Store) Revoke(ctx context.Context, id, actor string) error {
	return s.end(ctx, id, actor, KindResponsibility, Revoked)
}

func (s *Store) end(ctx context.Context, id, actor string, kind Kind, status string) error {
	a, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if a.Builtin != "" {
		return ErrBuiltin
	}
	if a.Kind != kind {
		return ErrWrongKind
	}
	return s.transition(ctx, id, actor, status, `status IN ('active', 'paused')`,
		`status = ?, paused_by = NULL, status_reason = NULL`, status)
}

func (s *Store) transition(ctx context.Context, id, actor, operation, guard, set string, args ...any) error {
	return s.withTx(ctx, func(tx *sql.Tx) error { return s.transitionTx(ctx, tx, id, actor, operation, guard, set, args...) })
}

func (s *Store) transitionTx(ctx context.Context, tx *sql.Tx, id, actor, operation, guard, set string, args ...any) error {
	now := s.Now()
	var kind string
	if err := tx.QueryRowContext(ctx, `SELECT kind FROM assignments WHERE id = ?`, id).Scan(&kind); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	// set and guard are constant SQL fragments from this file's callers; values go through args.
	res, err := tx.ExecContext(ctx, `UPDATE assignments SET `+set+`, updated_at = ? WHERE id = ? AND `+guard, //nolint:gosec // G202: only constant fragments are concatenated
		append(args, now.UnixMilli(), id)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrTerminated
	}
	return audit.Record(ctx, tx, now, id, actor, kind+"."+operation, id, nil)
}

func (s *Store) SetPolicy(ctx context.Context, id string, p policy.Policy, actor string) (int64, error) {
	var version int64
	err := s.withTx(ctx, func(tx *sql.Tx) (err error) {
		version, err = s.SetPolicyTx(ctx, tx, id, p, actor)
		return err
	})
	return version, err
}

func (s *Store) SetPolicyTx(ctx context.Context, tx *sql.Tx, id string, p policy.Policy, actor string) (int64, error) {
	var kind Kind
	if err := tx.QueryRowContext(ctx, `SELECT kind FROM assignments WHERE id = ?`, id).Scan(&kind); errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	} else if err != nil {
		return 0, err
	}
	if kind == KindResponsibility {
		if err := validateResponsibilityPolicy(p); err != nil {
			return 0, err
		}
	}
	if err := s.validate(p); err != nil {
		return 0, err
	}
	body, err := json.Marshal(p)
	if err != nil {
		return 0, err
	}
	now := s.Now()
	var version int64
	if err := tx.QueryRowContext(ctx, `UPDATE assignments SET policy_json = ?, policy_version = policy_version + 1, updated_at = ?
		WHERE id = ? RETURNING policy_version`, string(body), now.UnixMilli(), id).Scan(&version); err != nil {
		return 0, err
	}
	if err := audit.Record(ctx, tx, now, id, actor, string(kind)+".policy_updated", id, map[string]int64{"policy_version": version}); err != nil {
		return 0, err
	}
	return version, nil
}

func (s *Store) SetState(ctx context.Context, id string, state json.RawMessage, actor string) error {
	if !json.Valid(state) || len(state) == 0 || state[0] != '{' {
		return fmt.Errorf("%w: state must be a JSON object", ErrInvalid)
	}
	now := s.Now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	res, err := tx.ExecContext(ctx, `UPDATE assignments SET state_json = ?, updated_at = ? WHERE id = ?`, string(state), now.UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := audit.Record(ctx, tx, now, id, actor, "assignment.state_updated", id, map[string]json.RawMessage{"state": state}); err != nil {
		return err
	}
	return tx.Commit()
}
