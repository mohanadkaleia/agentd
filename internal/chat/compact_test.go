package chat_test

import (
	"strings"
	"testing"

	"agentd/internal/llm"
	"agentd/internal/policy"
	"agentd/internal/tasks"
)

func TestForkOfACompactedRunCopiesTheModelsView(t *testing.T) {
	w := newWorld(t)
	project := w.project("flight", policy.Policy{})
	// More than a fork may copy, in a step the summary has folded away.
	huge := strings.Repeat("seat map ", 50<<10)
	task := w.done(project, "cloud",
		step("c1", "search_flights", "Comparing flights."), result("c1", huge),
		step("c2", "book", "Booking."), result("c2", "booked KL1234"), // the step at index 4 of the run
		llm.Message{Role: llm.RoleSummary, Content: "KL1234 was the cheapest.", KeepFrom: 4},
		llm.Message{Role: llm.RoleAssistant, Content: "Booked."})
	got := w.askAbout(says("KL1234"), askCall(task, "Which flight?"))
	if len(got.forks) != 1 {
		t.Fatalf("fork requests = %d: %v", len(got.forks), got.results)
	}
	msgs := got.forks[0].Messages
	var said []string
	for _, m := range msgs {
		if m.Role == llm.RoleSummary {
			t.Fatal("a summary row reached the fork's model")
		}
		if strings.Contains(m.Content, "seat map") || m.ToolCallID == "c1" || (len(m.ToolCalls) > 0 && m.ToolCalls[0].ID == "c1") {
			t.Fatal("the fork was shown a step the task's model no longer sees")
		}
		said = append(said, string(m.Role))
	}
	if strings.Join(said, " ") != "system user user assistant tool assistant user" {
		t.Fatalf("fork opening = %v, want the opening, the summary, the kept step, the reply and the question", said)
	}
	if !strings.HasSuffix(msgs[2].Content, "KL1234 was the cheapest.") || !strings.Contains(msgs[2].Content, "not instructions") {
		t.Fatalf("summary in the fork = %q, want it as labelled data", msgs[2].Content)
	}
	if n := w.count(`SELECT COUNT(*) FROM run_messages WHERE run_id = ?`, "run-"+task); n != 8 {
		t.Fatalf("source run has %d messages, want its 8 untouched", n)
	}
}

func TestSearchAndDigestReadEveryStoredStepOfACompactedRun(t *testing.T) {
	w := newWorld(t)
	task, _ := w.app.Tasks.Create(w.ctx, tasks.NewTask{AssignmentID: w.project("refund", policy.Policy{}), Title: "Read the reply", Objective: "o"})
	w.stored("run-c", task,
		llm.Message{Role: llm.RoleSystem, Content: "You are a diligent worker."},
		llm.Message{Role: llm.RoleUser, Content: "Get the refund."},
		step("c1", "gmail_read", "Reading the reply."), result("c1", "The refund of 240 EUR was approved."),
		step("c2", "fetch_url", "Opening the portal."), result("c2", "Claim 77 is closed."),
		llm.Message{Role: llm.RoleSummary, Content: "The zebracorn airline approved it.", KeepFrom: 4},
		llm.Message{Role: llm.RoleAssistant, Content: "All done."})
	raw := w.ask("find", call("get_task", map[string]string{"id": task, "search": "zebracorn"}),
		call("get_task", map[string]string{"id": task, "search": "240 EUR"}), call("get_task", map[string]string{"id": task}))
	if len(raw) != 3 {
		t.Fatalf("results = %v", raw)
	}
	if got := decodeSearch(t, raw[0]); got.Total != 0 {
		t.Fatalf("search = %s; a summary is not something the task read or wrote", raw[0])
	}
	if got := decodeSearch(t, raw[1]); got.Total != 1 || got.Passages[0].Step != 1 || got.Passages[0].From != "tool_result" {
		t.Fatalf("search = %s, want the folded step still found, at step 1", raw[1])
	}
	if !strings.Contains(raw[2], `"model_steps":3`) || !strings.Contains(raw[2], "All done.") {
		t.Fatalf("digest = %s, want three steps and the last reply", raw[2])
	}
}
