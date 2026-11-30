package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"agentd/internal/assignments"
	"agentd/internal/assignments/watchdog"
	"agentd/internal/policy"
	"agentd/internal/scheduler"
	"agentd/internal/tools"
)

type Spec struct {
	Kind          assignments.Kind                `json:"kind"`
	Name          string                          `json:"name"`
	Objective     string                          `json:"objective"`
	Policy        policy.Policy                   `json:"policy"`
	Completion    assignments.Completion          `json:"completion"`
	Notifications *assignments.NotificationPolicy `json:"notifications"`
	Routes        []RouteSpec                     `json:"routes"`
	Schedules     []ScheduleSpec                  `json:"schedules"`
	Obligations   []ObligationSpec                `json:"obligations"`
}

type ObligationSpec struct {
	Description string            `json:"description"`
	Every       policy.Duration   `json:"every"`
	Grace       policy.Duration   `json:"grace"`
	Evidence    watchdog.Evidence `json:"evidence"`
	OnMiss      string            `json:"on_miss"`
	Skills      []string          `json:"skills"`
	Tier        string            `json:"tier,omitempty"`
}

type RouteSpec struct {
	Source        string            `json:"source"`
	Kind          string            `json:"kind"`
	Match         map[string]string `json:"match"`
	CoalesceField string            `json:"coalesce_field"`
	Skills        []string          `json:"skills"`
	Title         string            `json:"title"`
	Objective     string            `json:"objective"`
	Tier          string            `json:"tier,omitempty"`
}

type ScheduleSpec struct {
	Every     policy.Duration `json:"every"`
	Skills    []string        `json:"skills"`
	Title     string          `json:"title"`
	Objective string          `json:"objective"`
	Tier      string          `json:"tier,omitempty"`
}

func (s Spec) skillNames() [][]string {
	var out [][]string
	for _, r := range s.Routes {
		out = append(out, r.Skills)
	}
	for _, sc := range s.Schedules {
		out = append(out, sc.Skills)
	}
	for _, o := range s.Obligations {
		out = append(out, o.Skills)
	}
	return out
}

func (s Spec) validate() error {
	if s.Name == "" || s.Objective == "" {
		return fmt.Errorf("%w: name and objective are required", assignments.ErrInvalid)
	}
	if err := s.oneLineFields(); err != nil {
		return fmt.Errorf("%w: %w", assignments.ErrInvalid, err)
	}
	for _, r := range s.Routes {
		if r.Source == "" || r.Kind == "" || r.Title == "" || r.Objective == "" {
			return fmt.Errorf("%w: every route needs source, kind, title and objective", assignments.ErrInvalid)
		}
		if !policy.ValidTier(r.Tier) {
			return fmt.Errorf("%w: route tier %q is not one of fast, default, strong", assignments.ErrInvalid, r.Tier)
		}
	}
	for _, sc := range s.Schedules {
		if sc.Every.Duration <= 0 || sc.Title == "" || sc.Objective == "" {
			return fmt.Errorf("%w: every schedule needs a positive interval, title and objective", assignments.ErrInvalid)
		}
		if !policy.ValidTier(sc.Tier) {
			return fmt.Errorf("%w: schedule tier %q is not one of fast, default, strong", assignments.ErrInvalid, sc.Tier)
		}
	}
	for _, o := range s.Obligations {
		if !policy.ValidTier(o.Tier) {
			return fmt.Errorf("%w: obligation tier %q is not one of fast, default, strong", assignments.ErrInvalid, o.Tier)
		}
	}
	return nil
}

// oneLineFields refuses a field that is one line by nature but could add or reorder a line
// where it is shown. Names, ids, sources and kinds are printed unquoted, as identifiers, so
// they must also be bare; an objective may hold line breaks and is always shown quoted.
func (s Spec) oneLineFields() error {
	type field struct {
		name, value string
		ident       bool
	}
	// A name is shown quoted, so any space may stand between its words, but not around them.
	if tools.BreaksLine(s.Name) || s.Name != strings.TrimSpace(s.Name) || strings.Contains(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, s.Name), "  ") {
		return errors.New("name cannot contain a line break, control character or bidi control, start or end with a space, or have two spaces in a row")
	}
	var fields []field
	for i, r := range s.Routes {
		n := fmt.Sprintf("route %d", i+1)
		if err := matchOneLine(r.Match); err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
		fields = append(fields, field{n + " source", r.Source, true}, field{n + " kind", r.Kind, true},
			field{n + " coalesce_field", r.CoalesceField, true}, field{n + " title", r.Title, false})
	}
	for i, sc := range s.Schedules {
		fields = append(fields, field{fmt.Sprintf("schedule %d title", i+1), sc.Title, false})
	}
	for i, c := range s.Completion.Criteria {
		n := fmt.Sprintf("completion criterion %d", i+1)
		fields = append(fields, field{n + " id", c.ID, true}, field{n + " description", c.Description, false})
		if c.Event != nil {
			fields = append(fields, field{n + " event source", c.Event.Source, true}, field{n + " event kind", c.Event.Kind, true})
		}
	}
	for i, o := range s.Obligations {
		n := fmt.Sprintf("obligation %d", i+1)
		fields = append(fields, field{n + " description", o.Description, false})
		if o.Evidence.Event != nil {
			fields = append(fields, field{n + " event source", o.Evidence.Event.Source, true}, field{n + " event kind", o.Evidence.Event.Kind, true})
		}
	}
	for _, f := range fields {
		if f.ident && !bare(f.value) {
			return fmt.Errorf("%s %s", f.name, notBare)
		}
		if err := oneLine(f.name, f.value); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) Create(ctx context.Context, s Spec) (string, error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	id, err := a.CreateTx(ctx, tx, s)
	if err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// CreateTx creates an assignment with its routes, schedules and obligations in the caller's
// transaction, so either all of it exists or none of it does.
func (a *App) CreateTx(ctx context.Context, tx *sql.Tx, s Spec) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	for _, names := range s.skillNames() {
		if _, err := a.Skills.Resolve(names); err != nil {
			return "", fmt.Errorf("%w: %w", assignments.ErrInvalid, err)
		}
	}
	var id string
	var err error
	switch s.Kind {
	case assignments.KindProject:
		id, err = a.Assignments.CreateProjectTx(ctx, tx, assignments.NewProject{
			Name: s.Name, Objective: s.Objective, Policy: s.Policy, Completion: s.Completion,
		})
	case assignments.KindResponsibility:
		if s.Notifications == nil {
			return "", fmt.Errorf("%w: a responsibility needs a notifications policy", assignments.ErrInvalid)
		}
		id, err = a.Assignments.CreateResponsibilityTx(ctx, tx, assignments.NewResponsibility{
			Name: s.Name, Objective: s.Objective, Policy: s.Policy, Notifications: *s.Notifications,
		})
	default:
		return "", fmt.Errorf("%w: kind must be %q or %q", assignments.ErrInvalid, assignments.KindProject, assignments.KindResponsibility)
	}
	if err != nil {
		return "", err
	}
	for _, r := range s.Routes {
		if _, err := a.Scheduler.AddRouteTx(ctx, tx, scheduler.Route{
			AssignmentID: id, Source: r.Source, Kind: r.Kind, Match: r.Match, CoalesceField: r.CoalesceField,
			Skills: r.Skills, Title: r.Title, Objective: r.Objective, Tier: r.Tier,
		}); err != nil {
			return "", err
		}
	}
	for _, sc := range s.Schedules {
		if _, err := a.Scheduler.AddScheduleTx(ctx, tx, scheduler.Schedule{
			AssignmentID: id, Every: sc.Every.Duration, Skills: sc.Skills, Title: sc.Title, Objective: sc.Objective, Tier: sc.Tier,
		}); err != nil {
			return "", err
		}
	}
	for _, o := range s.Obligations {
		if _, err := a.Watchdog.AddTx(ctx, tx, watchdog.Obligation{
			AssignmentID: id, Description: o.Description, Every: o.Every.Duration, Grace: o.Grace.Duration,
			Evidence: o.Evidence, OnMiss: o.OnMiss, Skills: o.Skills, Tier: o.Tier,
		}); err != nil {
			return "", err
		}
	}
	return id, nil
}
