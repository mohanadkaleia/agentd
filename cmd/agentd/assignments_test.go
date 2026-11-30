package main

import (
	"bytes"
	"context"
	"encoding/json"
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
