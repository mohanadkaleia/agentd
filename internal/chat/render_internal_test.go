package chat

import (
	"encoding/json"
	"strings"
	"testing"
)

// A notification or report card stored before scrubbing existed is scrubbed when the chat
// model reads it.
func TestRenderScrubsStoredCards(t *testing.T) {
	for _, tc := range []struct {
		name, kind, title, text string
		want, notWant           string
	}{
		{"a notification with a secret", KindNotification, "token=EXAMPLE1", "Authorization: Bearer EXAMPLE2", "[redacted]", "EXAMPLE"},
		{"a report with a secret", KindReport, "token=EXAMPLE1", "Authorization: Bearer EXAMPLE2", "[redacted]", "EXAMPLE"},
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
