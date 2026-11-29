package runner_test

import (
	"context"
	"encoding/json"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"agentd/internal/gateway"
	"agentd/internal/llm"
	"agentd/internal/tasks"
	"agentd/internal/testutil/airline"
)

// The airline script, saying why next to each tool call except the last one.
func explainingScript(req llm.Request) llm.Message {
	m := airline.Script(req)
	if len(m.ToolCalls) > 0 && m.ToolCalls[0].Name != "schedule_followup" {
		m.Content = "Why " + m.ToolCalls[0].ID + ": the refund needs " + m.ToolCalls[0].Name + "."
	}
	return m
}

func TestStepNotesSurviveARestartOnce(t *testing.T) {
	h := newHarness(t, explainingScript)
	ctx := context.Background()
	started := h.clock.Now()
	h.app.Gateway.AfterExecute = func(a gateway.Action) {
		if a.ToolName == "send_email" {
			goruntime.Goexit()
		}
	}
	crashed := make(chan struct{})
	go func() {
		defer close(crashed)
		_, _ = h.app.Runner.RunOnce(ctx, "doomed") // never returns: AfterExecute ends the goroutine to simulate a crash
	}()
	<-crashed
	before, err := h.app.Runner.StepNotes(ctx, h.taskID)
	if err != nil || len(before) != 2 {
		t.Fatalf("notes at the crash = %+v, %v; want the two steps taken", before, err)
	}

	h.restart()
	h.clock.Advance(h.app.Runner.LeaseTTL + time.Second)
	resumed := h.clock.Now()
	h.drain()
	h.decideOnly(true)
	h.drain()
	h.expectStatus(tasks.Completed)

	notes, err := h.app.Runner.StepNotes(ctx, h.taskID)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		tool string
		at   time.Time
	}{{"web_search", started}, {"send_email", started}, {"send_email", resumed}}
	if len(notes) != len(want) {
		t.Fatalf("notes = %+v, want one for each of the %d steps that said why", notes, len(want))
	}
	for i, n := range notes {
		text := "Why call_" + string(rune('1'+i)) + ": the refund needs " + want[i].tool + "."
		if n.Step != i+1 || !n.At.Equal(want[i].at) || !slices.Equal(n.Tools, []string{want[i].tool}) || n.Text != text {
			t.Errorf("note %d = %+v, want step %d at %s calling %s saying %q", i, n, i+1, want[i].at, want[i].tool, text)
		}
	}
	if got := h.count(`SELECT step_count FROM runs`); got != 5 {
		t.Fatalf("steps = %d, want 5: three with a note, one without text and the final summary", got)
	}
}

func TestStepNotesAreShortSingleLines(t *testing.T) {
	long := strings.Repeat("Sending the é-mail again\nbecause the desk asked for the booking reference.\t ", 30)
	if len(long) < 2000 {
		t.Fatalf("test text is %d bytes, want at least 2000", len(long))
	}
	calls := []llm.ToolCall{{ID: "c", Name: "send_email", Arguments: json.RawMessage(`{}`)}, {ID: "d", Name: "notify", Arguments: json.RawMessage(`{}`)}}
	for _, tc := range []struct {
		name string
		msg  llm.Message
		want bool
	}{
		{"long text with tool calls", llm.Message{Content: long, ToolCalls: calls}, true},
		{"tool calls without text", llm.Message{ToolCalls: calls}, false},
		{"tool calls with blank text", llm.Message{Content: " \n\t", ToolCalls: calls}, false},
		{"text without tool calls", llm.Message{Content: "All done."}, false},
		{"thinking kept by the provider", llm.Message{ToolCalls: calls,
			Native: &llm.Native{Provider: "anthropic", Payload: json.RawMessage(`[{"type":"thinking","thinking":"private"}]`)}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, airline.Script)
			if _, err := h.db.Exec(`INSERT INTO runs (id, task_id, model_id, status, started_at) VALUES ('run_n', ?, 'm', 'running', 1)`, h.taskID); err != nil {
				t.Fatal(err)
			}
			tc.msg.Role = llm.RoleAssistant
			for i, m := range []llm.Message{{Role: llm.RoleSystem, Content: "s"}, {Role: llm.RoleUser, Content: "o"}, tc.msg} {
				body, _ := json.Marshal(m)
				if _, err := h.db.Exec(`INSERT INTO run_messages (run_id, seq, message_json, created_at) VALUES ('run_n', ?, ?, 1000)`, i, string(body)); err != nil {
					t.Fatal(err)
				}
			}
			notes, err := h.app.Runner.StepNotes(context.Background(), h.taskID)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.want {
				if len(notes) != 0 {
					t.Fatalf("notes = %+v, want none", notes)
				}
				return
			}
			if len(notes) != 1 {
				t.Fatalf("notes = %+v, want one", notes)
			}
			n := notes[0]
			if got := utf8.RuneCountInString(n.Text); got != 300 || !utf8.ValidString(n.Text) || strings.ContainsAny(n.Text, "\n\t") {
				t.Errorf("text = %q (%d characters), want one valid line of 300", n.Text, got)
			}
			if !strings.HasPrefix(n.Text, "Sending the é-mail again because the desk") || !strings.HasSuffix(n.Text, "…") {
				t.Errorf("text = %q, want the start of what was written, marked as cut", n.Text)
			}
			if n.Step != 1 || !n.At.Equal(time.UnixMilli(1000)) || !slices.Equal(n.Tools, []string{"send_email", "notify"}) {
				t.Errorf("note = %+v", n)
			}
		})
	}
}

func TestTranscriptMessagesCarryStepAndTime(t *testing.T) {
	h := newHarness(t, airline.Script)
	if _, err := h.db.Exec(`INSERT INTO runs (id, task_id, model_id, status, started_at) VALUES ('run_t', ?, 'm', 'running', 1)`, h.taskID); err != nil {
		t.Fatal(err)
	}
	search := []llm.ToolCall{{ID: "a", Name: "web_search", Arguments: json.RawMessage(`{}`)}}
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "s"},
		{Role: llm.RoleUser, Content: "o"},
		{Role: llm.RoleAssistant, Content: "Looking it up.", ToolCalls: search},
		{Role: llm.RoleTool, ToolCallID: "a", Content: "found"},
		{Role: llm.RoleAssistant, Content: "All done."},
	}
	for i, m := range msgs {
		body, _ := json.Marshal(m)
		if _, err := h.db.Exec(`INSERT INTO run_messages (run_id, seq, message_json, created_at) VALUES ('run_t', ?, ?, ?)`, i, string(body), 1000*(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := h.app.Runner.TranscriptMessages(context.Background(), h.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(msgs) {
		t.Fatalf("messages = %d, want %d", len(got), len(msgs))
	}
	for i, step := range []int{0, 0, 1, 1, 2} {
		m := got[i]
		if m.Step != step || !m.At.Equal(time.UnixMilli(int64(1000*(i+1)))) || m.Role != msgs[i].Role || m.Content != msgs[i].Content {
			t.Errorf("message %d = step %d at %s %s %q, want step %d at %d ms", i, m.Step, m.At, m.Role, m.Content, step, 1000*(i+1))
		}
	}
	if got[3].ToolCallID != "a" {
		t.Errorf("tool result = %+v, want the id of the call that produced it", got[3])
	}
}
