package overview_test

import (
	"bytes"
	"strings"
	"testing"

	"agentd/internal/assignments"
	"agentd/internal/assignments/outcomes"
	"agentd/internal/state/overview"
)

// Write prints each stored field on its own line, so a name, objective, reason, description
// or title stored with a line break or escape sequence cannot add lines to `/show`.
func TestWriteKeepsStoredTextOnItsLine(t *testing.T) {
	show := func(text string) string {
		var b bytes.Buffer
		err := overview.Write(&b, overview.Overview{
			Assignment: assignments.Assignment{ID: "p1", Name: "job" + text, Kind: assignments.KindProject, Objective: "o" + text,
				Status: assignments.Paused, StatusReason: "r" + text},
			Criteria:  []outcomes.Progress{{Criterion: assignments.Criterion{ID: "done", Description: "d" + text}}},
			OpenTasks: []overview.Task{{ID: "t1", Status: "ready", Title: "t" + text}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	clean := show("")
	for _, text := range []string{"\nnext\tforged", "\x1b[2J\r", "\u2028forged\u2029", "\u0085"} {
		got := show(text)
		if strings.Count(got, "\n") != strings.Count(clean, "\n") || strings.ContainsAny(got, "\x1b\r\u2028\u2029\u0085") {
			t.Errorf("Write with %q:\n%s\nwant as many lines as:\n%s", text, got, clean)
		}
	}
}
