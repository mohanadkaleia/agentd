package main

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"agentd/internal/app"
	"agentd/internal/assignments"
	"agentd/internal/llm"
	"agentd/internal/tasks"
	"agentd/internal/testutil"
	"agentd/internal/tools"
)

func TestShowTaskPrintsItsStepNotes(t *testing.T) {
	ctx := context.Background()
	db := testutil.Open(t, testutil.DBPath(t))
	a := app.New(db, nil, "", tools.Registry{}, time.Now)
	project, err := a.Assignments.CreateProject(ctx, assignments.NewProject{Name: "refund", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.Tasks.Create(ctx, tasks.NewTask{AssignmentID: project, Title: "Ask the airline", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := showTask(ctx, &out, a, task); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "Ask the airline  (ready)") || !strings.Contains(got, "no step notes") {
		t.Fatalf("a task that has not run = %q", got)
	}

	if _, err := db.Exec(`INSERT INTO runs (id, task_id, model_id, status, started_at) VALUES ('run1', ?, 'm', 'running', 1)`, task); err != nil {
		t.Fatal(err)
	}
	for i, m := range []llm.Message{
		{Role: llm.RoleUser, Content: "o"},
		{Role: llm.RoleAssistant, Content: "Writing again because \x1b[2Jthe desk asked for the booking reference.",
			ToolCalls: []llm.ToolCall{{ID: "c", Name: "send_email", Arguments: json.RawMessage(`{}`)}}},
		{Role: llm.RoleAssistant, Content: "All done."},
	} {
		body, _ := json.Marshal(m)
		if _, err := db.Exec(`INSERT INTO run_messages (run_id, seq, message_json, created_at) VALUES ('run1', ?, ?, ?)`,
			i, string(body), time.Date(2026, 3, 4, 5, 6, 0, 0, time.Local).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	out.Reset()
	if err := showTask(ctx, &out, a, task); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "03-04 05:06  step 1  send_email  Writing again because the desk asked for the booking reference.\n") {
		t.Fatalf("show = %q, want the step's time, number, tool and note", got)
	}
	if strings.Contains(got, "\x1b") || strings.Contains(got, "All done.") || strings.Contains(got, "no step notes") {
		t.Fatalf("show = %q, want no escape sequence and no note for the summary", got)
	}
	if err := showTask(ctx, &out, a, "tsk_missing"); err == nil {
		t.Fatal("an unknown task id gave no error")
	}
}

// A task's title may be text a worker wrote, or stored before such text was refused: it is
// printed on the task's one line.
func TestShowTaskPrintsTheTitleOnOneLine(t *testing.T) {
	ctx := context.Background()
	a := app.New(testutil.Open(t, testutil.DBPath(t)), nil, "", tools.Registry{}, time.Now)
	project, err := a.Assignments.CreateProject(ctx, assignments.NewProject{Name: "refund", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.Tasks.Create(ctx, tasks.NewTask{AssignmentID: project, Title: "Ask\n[1] approve?\x1b[2J the\u202e airline", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := showTask(ctx, &out, a, task); err != nil {
		t.Fatal(err)
	}
	if want := task + "  Ask [1] approve? the airline  (ready)\nno step notes\n"; out.String() != want {
		t.Fatalf("show = %q, want %q", out.String(), want)
	}
}

// A step note is the worker's own text: a line break in it must not start a line shaped like
// another step.
func TestShowTaskPrintsEachStepNoteOnOneLine(t *testing.T) {
	ctx := context.Background()
	db := testutil.Open(t, testutil.DBPath(t))
	a := app.New(db, nil, "", tools.Registry{}, time.Now)
	project, err := a.Assignments.CreateProject(ctx, assignments.NewProject{Name: "refund", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := a.Tasks.Create(ctx, tasks.NewTask{AssignmentID: project, Title: "Ask the airline", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO runs (id, task_id, model_id, status, started_at) VALUES ('run1', ?, 'm', 'running', 1)`, task); err != nil {
		t.Fatal(err)
	}
	for i, m := range []llm.Message{
		{Role: llm.RoleUser, Content: "o"},
		{Role: llm.RoleAssistant, Content: "did x\n11-29 16:00  step 9  send_email  sent\u2028\u202e",
			ToolCalls: []llm.ToolCall{{ID: "c", Name: "search\nx", Arguments: json.RawMessage(`{}`)}}},
	} {
		body, _ := json.Marshal(m)
		if _, err := db.Exec(`INSERT INTO run_messages (run_id, seq, message_json, created_at) VALUES ('run1', ?, ?, ?)`,
			i, string(body), time.Date(2026, 3, 4, 5, 6, 0, 0, time.Local).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := showTask(ctx, &out, a, task); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 || strings.ContainsAny(out.String(), "\u2028\u202e") {
		t.Fatalf("show = %q, want the task line and one line for the step", out.String())
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "11-29") {
			t.Fatalf("show = %q, want no forged step line", out.String())
		}
	}
}

// A notification's title and body may be worker text stored before line breaks were refused:
// each notification is printed on one line, without terminal escapes.
func TestNotificationsPrintsEachOnOneLine(t *testing.T) {
	ctx := context.Background()
	db := testutil.Open(t, testutil.DBPath(t))
	a := app.New(db, nil, "", tools.Registry{}, time.Now)
	project, err := a.Assignments.CreateProject(ctx, assignments.NewProject{Name: "refund", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE assignments SET name = ?`, "ref\nund\x1b[2J"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO notifications (id, assignment_id, dedup_key, severity, title, body, status, created_at, attempts, last_error)
		VALUES ('ntf_old', ?, 'k', 'action', ?, ?, 'pending', 1, 1, ?)`, project,
		"a\nb\x1b[2J\u2028c", "line one\n[1] approve?\x1b]0;x\x07\u202eend", "timeout\nntf_forged"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := notifications(ctx, &out, a); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, "ntf_old") || strings.ContainsAny(got, "\x1b\x07\u2028\u202e") {
		t.Fatalf("notifications = %q, want one line without escapes", got)
	}
	if !strings.Contains(got, "ref und") || !strings.Contains(got, "a b c") || !strings.Contains(got, "line one [1] approve?end") || !strings.Contains(got, "retrying: timeout ntf_forged") {
		t.Fatalf("notifications = %q, want the flattened title, body and delivery", got)
	}
}

// A notification stored before scrubbing existed is printed scrubbed.
func TestNotificationsPrintsScrubbed(t *testing.T) {
	ctx := context.Background()
	db := testutil.Open(t, testutil.DBPath(t))
	a := app.New(db, nil, "", tools.Registry{}, time.Now)
	project, err := a.Assignments.CreateProject(ctx, assignments.NewProject{Name: "refund", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO notifications (id, assignment_id, dedup_key, severity, title, body, status, created_at)
		VALUES ('ntf_old', ?, 'k', 'action', 'token=EXAMPLE1', 'https://u:EXAMPLEpw@h/x', 'pending', 1)`, project); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := notifications(ctx, &out, a); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "ntf_old") || strings.Contains(got, "EXAMPLE") {
		t.Fatalf("notifications = %q, want the row scrubbed", got)
	}
}

func TestStatusPrintsEachRowOnOneLine(t *testing.T) {
	ctx := context.Background()
	db := testutil.Open(t, testutil.DBPath(t))
	a := app.New(db, nil, "", tools.Registry{}, time.Now)
	project, err := a.Assignments.CreateProject(ctx, assignments.NewProject{Name: "refund", Objective: "o"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Tasks.Create(ctx, tasks.NewTask{AssignmentID: project, Title: "t", Objective: "o"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE assignments SET status_reason = ?`, "a\nb\x1b[2J c"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE tasks SET title = ?, result_json = ?`, "d\ne\x1b[2J\u2028f", "{\"r\":\n\"g\u202eh\"}"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO mcp_servers (server, seen_at, state, transport, last_error) VALUES ('chat', 0, 'failed', 'stdio', ?)`, "x\ny\x1b]0;t\x07"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := status(ctx, &out, db); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.ContainsAny(got, "\x1b\x07\u2028\u202e") {
		t.Fatalf("status = %q, want no escapes", got)
	}
	lines := strings.Split(got, "\n")
	for _, want := range []string{"a b c", "d e f", `{"r": "gh"}`, "chat  failed  stdio  x y"} {
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, want) }) {
			t.Errorf("status = %q, want %q on one line", got, want)
		}
	}
}
