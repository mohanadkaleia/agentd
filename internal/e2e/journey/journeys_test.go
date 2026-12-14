package journey_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"agentd/internal/chat"
	"agentd/internal/llm"
)

func hello(string, llm.Request) llm.Message { return llm.Message{Content: "Hello, I am here."} }

// The owner opens agentd for the first time, says hi and gets an answer.
func TestFirstRun(t *testing.T) {
	t.Parallel()
	j := start(t, hello)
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
	j := start(t, hello)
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
