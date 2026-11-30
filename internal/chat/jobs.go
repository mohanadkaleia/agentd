package chat

import (
	"context"
	"fmt"
	"strings"
	"time"

	"agentd/internal/state/overview"
	"agentd/internal/tools"
)

// cmdJobs lists the owner's jobs in two groups: the ones that keep running
// (responsibilities) and the ones that end (projects). An argument narrows it.
func (s *Service) cmdJobs(ctx context.Context, c call) (string, error) {
	want := ""
	if len(c.args) > 0 {
		want = strings.ToLower(c.args[0])
	}
	switch want {
	case "", "all", "recurring", "projects":
	default:
		return "", fmt.Errorf("usage: /jobs [recurring|projects|all]")
	}
	statuses := "'active', 'paused'"
	if want == "all" {
		statuses += ", 'completed', 'cancelled', 'revoked'"
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM assignments WHERE builtin IS NULL AND status IN (`+statuses+`)
		ORDER BY created_at, id`)
	if err != nil {
		return "", err
	}
	ids, err := strings1(rows)
	if err != nil {
		return "", err
	}
	c.from(ids...)
	type job struct{ name, runs, next string }
	var recurring, projects []job
	width := 0
	for _, id := range ids {
		o, err := overview.Get(ctx, s.Runner, id)
		if err != nil {
			return "", err
		}
		a := o.Assignment
		j := job{name: tools.Flat(a.Name), next: nextWords(o.Next, s.Runner.Now())}
		if a.Status != "active" {
			j.next = a.Status
		}
		if j.runs, err = s.runsWords(ctx, id); err != nil {
			return "", err
		}
		if a.Kind == "responsibility" {
			recurring = append(recurring, j)
		} else {
			projects = append(projects, j)
		}
		width = max(width, len([]rune(j.name)))
	}
	var b strings.Builder
	group := func(title string, jobs []job, empty string) {
		fmt.Fprintf(&b, "%s (%d)\n", title, len(jobs))
		if len(jobs) == 0 {
			fmt.Fprintf(&b, "  %s\n", empty)
		}
		for _, j := range jobs {
			fmt.Fprintf(&b, "  %-*s  %-13s %s\n", width, j.name, j.runs, j.next)
		}
	}
	if want != "projects" {
		group("RECURRING", recurring, "none yet. Ask for one in plain words: \"every morning, check ...\"")
	}
	if want != "recurring" {
		group("PROJECTS", projects, "none yet. Ask for one in plain words: \"get me a refund for ...\"")
	}
	if len(ids) > 0 {
		b.WriteString("One job in detail: /show <name>. Stop new work: /pause <name>.\n")
	}
	return b.String(), nil
}

// runsWords says when a job runs: on its schedule, on events, or only when asked.
func (s *Service) runsWords(ctx context.Context, id string) (string, error) {
	var schedules, routes int
	var every int64
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM schedules WHERE assignment_id = ?1 AND enabled = 1),
		COALESCE((SELECT MIN(interval_ms) FROM schedules WHERE assignment_id = ?1 AND enabled = 1), 0),
		(SELECT COUNT(*) FROM event_routes WHERE assignment_id = ?1)`, id).Scan(&schedules, &every, &routes)
	if err != nil {
		return "", err
	}
	switch {
	case schedules > 0 && routes > 0:
		return everyWords(time.Duration(every)*time.Millisecond) + " + events", nil
	case schedules > 0:
		return everyWords(time.Duration(every) * time.Millisecond), nil
	case routes > 0:
		return "on events", nil
	}
	return "when asked", nil
}

func everyWords(d time.Duration) string {
	switch {
	case d == 7*24*time.Hour:
		return "every week"
	case d == 24*time.Hour:
		return "every day"
	case d == time.Hour:
		return "every hour"
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("every %d days", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("every %dh", d/time.Hour)
	}
	return "every " + d.Round(time.Minute).String()
}

// nextWords is a job's next expected step with its time in everyday words.
func nextWords(e overview.Expected, now time.Time) string {
	if e.At.IsZero() {
		return e.What
	}
	return e.What + ", " + whenWords(e.At, now)
}

func whenWords(at, now time.Time) string {
	at, now = at.Local(), now.Local()
	day := func(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()) }
	switch days := int(day(at).Sub(day(now)).Hours() / 24); {
	case days == 0:
		return "today " + at.Format("15:04")
	case days == 1:
		return "tomorrow " + at.Format("15:04")
	case days > 1 && days < 7:
		return at.Format("Mon 15:04")
	}
	return at.Format("Jan 2 15:04")
}
