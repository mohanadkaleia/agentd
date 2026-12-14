package journey_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentd/internal/chat"
	"agentd/internal/chat/chattest"
	"agentd/internal/llm"
)

func hello(string, llm.Request) llm.Message { return llm.Message{Content: "Hello, I am here."} }

// The owner opens agentd for the first time, says hi and gets an answer.
func TestFirstRun(t *testing.T) {
	t.Parallel()
	j := start(t, hello, nil)
	sent := j.say("hi")
	if got := j.await("the agent's reply to hi", replyTo(sent)).Text(); got != "Hello, I am here." {
		t.Fatalf("reply = %q, want the scripted text", got)
	}
	for _, m := range j.thread() {
		if m.Kind == chat.KindError {
			t.Fatalf("error in the thread: %s\n%s", m.Text(), j.dump())
		}
	}
}

// The owner's API key is refused for a while: each message gets an error that says so,
// the refused calls spend nothing, and once the key is fixed the chat answers again.
func TestBadKeyThenFixed(t *testing.T) {
	t.Parallel()
	j := start(t, hello, nil)
	j.model.fail(llm.NotBilled(errors.New("401 invalid x-api-key")))
	for i := 1; i <= 3; i++ {
		sent := j.say(fmt.Sprintf("message %d", i))
		j.await(fmt.Sprintf("the bad-key error for message %d", i), func(m chat.Message) bool {
			return m.Author == chat.System && m.Kind == chat.KindError && m.TurnTaskID == sent.TurnTaskID &&
				strings.Contains(m.Text(), "the API key was refused")
		})
	}
	var open, total int
	if err := j.app.DB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FILTER (WHERE status != 'settled'), COUNT(*) FROM model_reservations`).Scan(&open, &total); err != nil {
		t.Fatal(err)
	}
	if open != 0 || total < 3 {
		t.Fatalf("reservations: %d of %d not settled, want 0 of at least 3\n%s", open, total, j.dump())
	}
	j.model.fail(nil)
	sent := j.say("are you there?")
	j.await("the agent's reply once the key is fixed", replyTo(sent))
}

var responsibilityID = regexp.MustCompile(`rsp_[0-9a-f]+`)

// situation is the turn's situation message, where the chat lists the owner's assignments.
func situation(req llm.Request) string {
	for _, m := range req.Messages {
		if strings.HasPrefix(m.Content, "Situation") {
			return m.Content
		}
	}
	return ""
}

var plantReminder = map[string]any{"spec": map[string]any{
	"kind": "responsibility", "name": "water-plants", "objective": "Remind the owner to water the plants.",
	"policy": map[string]any{
		"tools":  map[string]any{"notify": map[string]string{"mode": "allow"}},
		"limits": map[string]any{"max_llm_spend_usd": 10, "budget_period": "720h"},
	},
	"notifications": map[string]any{"min_severity": "info", "dedup_window": "1h", "max_per_day": 5},
	"schedules":     []any{map[string]any{"every": "24h", "title": "Plant reminder", "objective": "Tell the owner to water the plants."}},
}}

func reminderTurn(owner string, req llm.Request) llm.Message {
	_, afterTool := chattest.LastTool(req)
	switch {
	case strings.Contains(owner, "remind me"):
		if !afterTool {
			return chattest.Call("p", "propose_assignment", plantReminder)
		}
		return llm.Message{Content: "I drafted a daily reminder. Approve the card to start it."}
	case strings.Contains(owner, "stop the plant reminder"):
		if !afterTool {
			return chattest.Call("s", chat.PauseTool, map[string]string{
				"assignment_id": responsibilityID.FindString(situation(req)), "reason": "the owner asked"})
		}
		return llm.Message{Content: "Paused the plant reminder."}
	}
	return llm.Message{Content: "Noted."}
}

// The owner asks for a daily reminder, approves its card, gets reminded on two days,
// pauses it from the chat, and is not reminded again however many days pass.
func TestReminder(t *testing.T) {
	t.Parallel()
	var fired atomic.Int64
	j := start(t, reminderTurn, func(req llm.Request) llm.Message {
		if _, afterTool := chattest.LastTool(req); afterTool {
			return llm.Message{Content: "Reminded the owner."}
		}
		return chattest.Call("n", "notify", map[string]any{"severity": "attention", "title": "Water the plants",
			"body": "Time to water the plants.", "dedup_key": fmt.Sprintf("plants-%d", fired.Add(1))})
	})
	sent := j.say("Please remind me every day to water the plants.")
	card := j.await("the reminder's proposal card", func(m chat.Message) bool {
		return m.Kind == chat.KindProposal && m.Status == "pending" && strings.Contains(m.Card().Title, "water-plants")
	})
	if n := j.count(`SELECT COUNT(*) FROM assignments WHERE builtin IS NULL`); n != 0 {
		t.Fatalf("%d assignments exist before the approval, want 0\n%s", n, j.dump())
	}
	j.decide(card, true)
	j.await("the reply to the reminder request", replyTo(sent))
	var id string
	j.until("the reminder exists", func() bool {
		err := j.app.DB.QueryRowContext(context.Background(), `SELECT id FROM assignments WHERE name = 'water-plants'`).Scan(&id)
		return err == nil
	})
	notified := func(n int) {
		t.Helper()
		j.until(fmt.Sprintf("%d notification card(s)", n), func() bool {
			c := 0
			for _, m := range j.thread() {
				if m.Kind == chat.KindNotification && m.Card().Title == "Water the plants" {
					c++
				}
			}
			return c == n
		})
		j.until(fmt.Sprintf("%d phone delivery(ies)", n), func() bool { return len(j.phone.delivered()) == n })
		j.until(fmt.Sprintf("%d completed reminder task(s)", n), func() bool {
			return j.count(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ? AND status = 'completed'`, id) == n
		})
	}
	notified(1)
	j.skip(24*time.Hour + time.Minute)
	notified(2)

	sent = j.say("Please stop the plant reminder.")
	if got := j.await("the reply to stop", replyTo(sent)).Text(); got != "Paused the plant reminder." {
		t.Fatalf("reply = %q, want the scripted text\n%s", got, j.dump())
	}
	var a struct {
		Status string `json:"status"`
	}
	j.do(http.MethodGet, "/api/assignments/"+id, nil, &a)
	if a.Status != "paused" {
		t.Fatalf("status = %s, want paused\n%s", a.Status, j.dump())
	}

	j.skip(72 * time.Hour)
	sent = j.say("thanks")
	j.await("the reply to thanks", replyTo(sent))
	if n, err := j.app.Scheduler.FireSchedules(context.Background()); err != nil || n != 0 {
		t.Fatalf("FireSchedules = %d, %v, want 0 fired", n, err)
	}
	if n, sent := j.count(`SELECT COUNT(*) FROM tasks WHERE assignment_id = ?`, id), len(j.phone.delivered()); n != 2 || sent != 2 {
		t.Fatalf("%d tasks and %d deliveries after the pause, want 2 and 2\n%s", n, sent, j.dump())
	}
}

var letter = map[string]string{"to": "bob@example.com", "subject": "Weekly letter", "body": "Hello Bob,\nhere is this week's letter."}

// A responsibility whose email needs approval stops at a card that shows exactly what
// will be sent; approving sends it once, rejecting sends nothing, and either way the task ends.
func TestApprovalRoundTrip(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		approve             bool
		sent                int
		card, actionOutcome string
	}{
		{"approve", true, 1, "approved", "succeeded"},
		{"reject", false, 0, "rejected", "denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			j := start(t, hello, func(req llm.Request) llm.Message {
				if r, afterTool := chattest.LastTool(req); afterTool {
					return llm.Message{Content: "Finished: " + r}
				}
				return chattest.Call("e", "send_email", letter)
			})
			j.do(http.MethodPost, "/api/assignments", map[string]any{
				"kind": "responsibility", "name": "weekly-letter", "objective": "Send Bob the weekly letter.",
				"policy": map[string]any{
					"tools":  map[string]any{"send_email": map[string]string{"mode": "approval"}},
					"limits": map[string]any{"max_llm_spend_usd": 10, "budget_period": "720h"},
				},
				"notifications": map[string]any{"min_severity": "info", "dedup_window": "1h", "max_per_day": 5},
				"schedules":     []any{map[string]any{"every": "168h", "title": "Weekly letter", "objective": "Email Bob the weekly letter."}},
			}, nil)

			card := j.await("the approval card", func(m chat.Message) bool { return m.Kind == chat.KindApproval && m.Status == "pending" })
			c := card.Card()
			var args map[string]string
			if err := json.Unmarshal(c.Arguments, &args); err != nil || !reflect.DeepEqual(args, letter) ||
				c.Tool != "send_email" || c.Resource != letter["to"] {
				t.Fatalf("card = %+v, want send_email to %s with the letter", c, letter["to"])
			}
			var pending []struct {
				ID  string `json:"id"`
				SHA string `json:"arguments_sha256"`
			}
			j.do(http.MethodGet, "/api/approvals", nil, &pending)
			if len(pending) != 1 || pending[0].ID != card.RefID || pending[0].SHA != c.ArgumentsHash {
				t.Fatalf("pending approvals = %+v, want only %s with hash %s", pending, card.RefID, c.ArgumentsHash)
			}
			if n := j.count(`SELECT COUNT(*) FROM tasks WHERE id = ? AND status = 'waiting_approval'`, c.TaskID); n != 1 {
				t.Fatalf("task %s is not waiting for approval\n%s", c.TaskID, j.dump())
			}

			j.decide(card, tc.approve)
			j.until("the task completes", func() bool {
				return j.count(`SELECT COUNT(*) FROM tasks WHERE id = ? AND status = 'completed'`, c.TaskID) == 1
			})
			if n := j.count(`SELECT COUNT(*) FROM mock_mailbox WHERE recipient = ? AND subject = ? AND body = ?`,
				letter["to"], letter["subject"], letter["body"]); n != tc.sent {
				t.Fatalf("%d copies of the letter sent, want %d", n, tc.sent)
			}
			if n := j.count(`SELECT COUNT(*) FROM mock_mailbox`); n != tc.sent {
				t.Fatalf("%d emails sent, want %d", n, tc.sent)
			}
			if n := j.count(`SELECT COUNT(*) FROM approvals WHERE status = 'pending'`); n != 0 {
				t.Fatalf("%d approvals still pending", n)
			}
			j.await("the card marked "+tc.card, func(m chat.Message) bool { return m.ID == card.ID && m.Status == tc.card })
			if n := j.count(`SELECT COUNT(*) FROM actions WHERE tool_name = 'send_email' AND status = ?`, tc.actionOutcome); n != 1 {
				t.Fatalf("no send_email action %s\n%s", tc.actionOutcome, j.dump())
			}
		})
	}
}

// Whatever the model does wrong, the owner's message gets something back in the thread.
func TestOwnerAlwaysSeesAMessage(t *testing.T) {
	t.Parallel()
	bad := map[string]any{"spec": map[string]any{"kind": "project", "name": "x"}}
	from := func(sent chat.Message, kind string, check func(string) bool) func(chat.Message) bool {
		return func(m chat.Message) bool {
			return m.Author == chat.System && m.Kind == kind && m.TurnTaskID == sent.TurnTaskID && check(m.Text())
		}
	}
	empty := func(s string) bool { return s == "The model finished without a reply. Ask again." }
	cases := []struct {
		name     string
		turn     func(string, llm.Request) llm.Message
		fail     error
		kind     string
		text     func(string) bool
		proposal bool
	}{
		{name: "empty reply", turn: func(string, llm.Request) llm.Message { return llm.Message{} },
			kind: chat.KindNotice, text: empty},
		{name: "blank reply", turn: func(string, llm.Request) llm.Message { return llm.Message{Content: " \n\t"} },
			kind: chat.KindNotice, text: empty},
		{name: "every draft fails", turn: func(_ string, req llm.Request) llm.Message {
			if _, after := chattest.LastTool(req); after {
				return llm.Message{Content: "Approve the card I made."}
			}
			return chattest.Call("p", "propose_assignment", bad)
		}, kind: chat.KindNotice, text: func(s string) bool {
			return strings.HasPrefix(s, "No proposal was created, so there is nothing to approve.") &&
				strings.Contains(s, "name and objective are required")
		}},
		{name: "failed drafts counted", turn: func(_ string, req llm.Request) llm.Message {
			calls := 0
			for _, m := range req.Messages {
				calls += len(m.ToolCalls)
			}
			switch calls {
			case 0:
				return chattest.Call("p1", "propose_assignment", bad)
			case 1:
				return chattest.Call("p2", "propose_assignment", plantReminder)
			}
			return llm.Message{Content: "Drafted."}
		}, kind: chat.KindNotice, text: func(s string) bool {
			return strings.HasPrefix(s, "1 draft attempt(s) failed before this proposal; the last: propose_assignment:")
		}, proposal: true},
		{name: "model keeps failing", turn: hello, fail: errors.New("500 internal server error"),
			kind: chat.KindError, text: func(s string) bool {
				return strings.HasPrefix(s, "I could not reach the model (500 internal server error)")
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			j := start(t, tc.turn, nil)
			j.model.fail(tc.fail)
			sent := j.say("hello?")
			j.await("the system's message", from(sent, tc.kind, tc.text))
			if tc.proposal {
				j.await("the pending proposal card", func(m chat.Message) bool {
					return m.Kind == chat.KindProposal && m.Status == "pending" && strings.Contains(m.Card().Title, "water-plants")
				})
			}
		})
	}
}
