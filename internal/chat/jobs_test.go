package chat

import (
	"testing"
	"time"

	"agentd/internal/state/overview"
)

func TestJobTimesReadInEverydayWords(t *testing.T) {
	now := time.Date(2026, 11, 24, 22, 0, 0, 0, time.Local)
	for d, want := range map[time.Duration]string{
		24 * time.Hour: "every day", 168 * time.Hour: "every week", time.Hour: "every hour",
		72 * time.Hour: "every 3 days", 6 * time.Hour: "every 6h", 90 * time.Minute: "every 1h30m0s",
	} {
		if got := everyWords(d); got != want {
			t.Fatalf("everyWords(%s) = %q, want %q", d, got, want)
		}
	}
	for at, want := range map[time.Time]string{
		now.Add(time.Hour):           "today 23:00",
		now.Add(24 * time.Hour):      "tomorrow 22:00",
		now.Add(3 * 24 * time.Hour):  "Fri 22:00",
		now.Add(10 * 24 * time.Hour): "Dec 4 22:00",
	} {
		if got := whenWords(at, now); got != want {
			t.Fatalf("whenWords(%s) = %q, want %q", at, got, want)
		}
	}
	if got := nextWords(overview.Expected{What: "idle"}, now); got != "idle" {
		t.Fatalf("a step with no time: %q", got)
	}
}
