package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agentd/internal/policy"
	"agentd/internal/runner"
	"agentd/internal/state/system"
	"agentd/internal/testutil"
)

// A notification, report or question card stored before scrubbing existed is scrubbed when the chat
// model reads it.
func TestRenderScrubsStoredCards(t *testing.T) {
	for _, tc := range []struct {
		name, kind, title, text string
		want, notWant           string
	}{
		{"a notification with a secret", KindNotification, "token=EXAMPLE1", "Authorization: Bearer EXAMPLE2", "[redacted]", "EXAMPLE"},
		{"a report with a secret", KindReport, "token=EXAMPLE1", "Authorization: Bearer EXAMPLE2", "[redacted]", "EXAMPLE"},
		{"a question", KindQuestion, "use token=EXAMPLE1", "", "[redacted]", "EXAMPLE"},
		{"a readable notification", KindNotification, "Refund sent", "Order 42 refunded", "Refund sent", "[redacted]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(Card{Title: tc.title, Text: tc.text})
			if err != nil {
				t.Fatal(err)
			}
			got := render(Message{Author: System, Kind: tc.kind, Body: b}, "").Content
			if !strings.Contains(got, tc.want) || strings.Contains(got, tc.notWant) {
				t.Fatalf("render = %q, want %q and no %q", got, tc.want, tc.notWant)
			}
		})
	}
}

// The halt reason is typed by the owner and may hold a credential; the chat model reads it
// scrubbed.
func TestSituationScrubsTheHaltReason(t *testing.T) {
	ctx := context.Background()
	db := testutil.Open(t, testutil.DBPath(t))
	if err := system.Halt(ctx, db, time.Now(), "owner", "token=EXAMPLE1"); err != nil {
		t.Fatal(err)
	}
	got, err := (&Service{DB: db, Now: time.Now, Runner: &runner.Runner{}}).situation(ctx, false, "m", policy.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "EMERGENCY STOP") || strings.Contains(got, "EXAMPLE") {
		t.Fatalf("situation = %q, want the stop with its reason scrubbed", got)
	}
}
