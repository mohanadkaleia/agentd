package chat_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"agentd/internal/chat"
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
	if strings.Join(said, " ") != "system user user user assistant tool assistant user" {
		t.Fatalf("fork opening = %v, want the opening, the summary, the count of folded calls, the kept step, the reply and the question", said)
	}
	if want := "Tool calls made in the steps no longer shown (counted by agentd): search_flights 1 (1 succeeded)"; msgs[3].Content != want {
		t.Fatalf("fork opening[3] = %q, want %q", msgs[3].Content, want)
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

func TestChatTurnCompactsAndReplies(t *testing.T) {
	w := newWorld(t)
	task, _ := w.app.Tasks.Create(w.ctx, tasks.NewTask{AssignmentID: w.project("refund", policy.Policy{}), Title: "Read the reply", Objective: "o"})
	stored := []llm.Message{{Role: llm.RoleSystem, Content: "You work on the refund."}, {Role: llm.RoleUser, Content: "Get the refund."}}
	for i := range 6 {
		id := fmt.Sprint("c", i)
		stored = append(stored, step(id, "gmail_read", "Reading."), result(id, fmt.Sprint("refund letter ", i, " ", strings.Repeat("the refund was approved. ", 60))))
	}
	w.stored("run-long", task, stored...)

	const earlier, question, final, summaryText = "An earlier reply.", "What did the airline write about the refund?", "They approved it.", "SUMMARY-OF-THE-TURN"
	w.model.reply = func(llm.Request) (llm.Message, error) { return llm.Message{Content: earlier}, nil }
	w.say("hello")
	w.drain()

	// The turn reads the task five times, one step each, then answers. It works out its next
	// step from the last call in the request, so a folded step does not change its answer.
	var opening []llm.Message
	var steps, summaries []llm.Request
	w.model.reply = func(req llm.Request) (llm.Message, error) {
		if len(req.Tools) == 0 {
			summaries = append(summaries, req)
			return llm.Message{Content: summaryText}, nil
		}
		if opening == nil {
			opening = req.Messages
			body, _ := json.Marshal(opening)
			w.app.Runner.CompactBytes = len(body) + 4000 // the opening is most of the threshold
		}
		steps = append(steps, req)
		done := 0
		for _, m := range req.Messages {
			for _, c := range m.ToolCalls {
				_, _ = fmt.Sscanf(c.ID, "r%d", &done) // every call id is r<step>
			}
		}
		if done == 5 {
			return llm.Message{Content: final}, nil
		}
		args, _ := json.Marshal(map[string]any{"id": task, "search": "refund", "search_offset": done})
		return llm.Message{Content: "Reading more.", ToolCalls: []llm.ToolCall{{ID: fmt.Sprint("r", done+1), Name: "get_task", Arguments: args}}}, nil
	}
	stream := &streaming{provider: w.model}
	w.app.Runner.Model = stream
	deltas, stop := w.app.Chat.SubscribeDeltas()
	defer stop()
	w.say(question)
	w.drain()

	replies := w.by(chat.Agent, chat.KindText)
	if len(replies) != 2 || replies[1].Text() != final {
		t.Fatalf("replies = %d, want the turn's answer written to the conversation", len(replies))
	}
	if len(steps) != 6 || len(summaries) == 0 {
		t.Fatalf("the turn made %d steps and %d summarising calls, want 6 steps and a summary", len(steps), len(summaries))
	}
	if n := len(opening); opening[n-1].Content != question || !reflect.DeepEqual(opening[n-2], llm.Message{Role: llm.RoleAssistant, Content: earlier}) {
		t.Fatalf("the turn's opening does not end with the earlier reply and the question: %+v", opening[n-2:])
	}
	folded := false
	for i, req := range steps {
		if !reflect.DeepEqual(req.Messages[:len(opening)], opening) {
			t.Fatalf("step %d does not start with the opening word for word", i)
		}
		for _, m := range req.Messages {
			if m.Role == llm.RoleSummary {
				t.Fatalf("a summary row reached the model at step %d", i)
			}
			folded = folded || strings.HasSuffix(m.Content, summaryText)
		}
	}
	if !folded {
		t.Fatal("no step was shown the summary")
	}
	if len(stream.streamed) == 0 {
		t.Fatal("the turn was not streamed, so this test cannot tell a summary's stream apart")
	}
	for _, req := range stream.streamed {
		if len(req.Tools) == 0 {
			t.Fatal("a summarising call was streamed")
		}
	}
	for {
		select {
		case d := <-deltas:
			if strings.Contains(d.Text, summaryText) {
				t.Fatalf("the summary was streamed to the owner: %q", d.Text)
			}
			continue
		default:
		}
		break
	}
	if n := w.count(`SELECT COUNT(*) FROM conversation_messages WHERE body_json LIKE ?`, "%"+summaryText+"%"); n != 0 {
		t.Fatalf("the summary was written to the conversation %d times", n)
	}
}
