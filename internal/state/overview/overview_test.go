package overview_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"agentd/internal/app"
	"agentd/internal/assignments"
	"agentd/internal/assignments/outcomes"
	"agentd/internal/llm/scripted"
	"agentd/internal/state/overview"
	"agentd/internal/state/system"
	"agentd/internal/tasks"
	"agentd/internal/testutil"
	"agentd/internal/testutil/airline"
	"agentd/internal/tools"
)

// Write prints each stored field on its own line, so a name, objective, reason, description
// or title stored with a line break or escape sequence cannot add lines to `/show`.
func TestWriteKeepsStoredTextOnItsLine(t *testing.T) {
	show := func(text string) string {
		var b bytes.Buffer
		err := overview.Write(&b, overview.Overview{
			Assignment: assignments.Assignment{ID: "p1", Name: "job" + text, Kind: assignments.KindProject, Objective: "o" + text,
				Status: assignments.Paused, StatusReason: "r" + text},
			Criteria:  []outcomes.Progress{{Criterion: assignments.Criterion{ID: "done", Description: "d" + text}}},
			OpenTasks: []overview.Task{{ID: "t1", Status: "ready", Title: "t" + text}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	clean := show("")
	for _, text := range []string{"\nnext\tforged", "\x1b[2J\r", "\u2028forged\u2029", "\u0085"} {
		got := show(text)
		if strings.Count(got, "\n") != strings.Count(clean, "\n") || strings.ContainsAny(got, "\x1b\r\u2028\u2029\u0085") {
			t.Errorf("Write with %q:\n%s\nwant as many lines as:\n%s", text, got, clean)
		}
	}
}

// A waiting reason and a stop reason may hold a tool's connect error, which may echo a header
// or a URL with a password; every place that shows them shows them scrubbed.
func TestWaitingAndStopReasonsAreScrubbed(t *testing.T) {
	ctx := context.Background()
	clock := testutil.NewClock()
	db := testutil.Open(t, testutil.DBPath(t))
	a := app.New(db, scripted.Provider(airline.Script), "scripted", tools.NewRegistry(tools.WebSearch{}), clock.Now)
	project, _, err := airline.Seed(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"waiting_event", "ready"} {
		id, err := a.Tasks.Create(ctx, tasks.NewTask{AssignmentID: project, Title: "Wait", Objective: "o"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE tasks SET status = 'cancelled' WHERE assignment_id = ? AND id != ?`, project, id); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE tasks SET status = ?, result_json = ? WHERE id = ?`, status,
			`{"waiting":"mcp files: Authorization: Bearer SECRET1"}`, id); err != nil {
			t.Fatal(err)
		}
		o, err := overview.Get(ctx, a.Runner, project)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err := overview.Write(&b, o); err != nil {
			t.Fatal(err)
		}
		if len(o.OpenTasks) != 1 {
			t.Fatalf("%s: open tasks = %+v, want one", status, o.OpenTasks)
		}
		for name, text := range map[string]string{"waiting": o.OpenTasks[0].Waiting, "next": o.Next.What, "status": b.String()} {
			if strings.Contains(text, "SECRET") || !strings.Contains(text, "mcp files: Authorization: [redacted]") {
				t.Errorf("%s task: %s = %q, want the reason with its secret redacted", status, name, text)
			}
		}
	}
	if err := system.Halt(ctx, db, clock.Now(), "test", "token=SECRET2"); err != nil {
		t.Fatal(err)
	}
	o, err := overview.Get(ctx, a.Runner, project)
	if err != nil || strings.Contains(o.Next.What, "SECRET") || !strings.Contains(o.Next.What, "token=[redacted]") {
		t.Fatalf("halted next = %q, %v; want the stop reason with its secret redacted", o.Next.What, err)
	}
}
