package chat

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"agentd/internal/assignments"
	"agentd/internal/policy"
	"agentd/internal/testutil"
)

// A message that code wrote about work is a card whatever its kind, so a kind added later
// is withheld like the others; one that names no assignment and no task is not.
func TestSystemMessageOfAnotherKindIsJudgedAsACard(t *testing.T) {
	ctx := context.Background()
	db := testutil.Open(t, testutil.DBPath(t))
	store := &assignments.Store{DB: db, Now: time.Now}
	clinic, err := store.CreateProject(ctx, assignments.NewProject{Name: "clinic", Objective: "o",
		Policy: policy.Policy{Models: policy.ModelPolicy{LocalOnly: true}}})
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: db}
	about, _ := json.Marshal(Card{Title: "t", AssignmentID: clinic, Assignment: "clinic"})
	for _, tc := range []struct {
		name string
		m    Message
		want string
	}{
		{"a new kind about a local-only job", Message{Author: System, Kind: "digest", Body: about}, cardWithheld},
		{"a new kind about no job", Message{Author: System, Kind: "digest", Body: body("Nothing ran today.")}, ""},
		{"a notice", Message{Author: System, Kind: KindNotice, Body: about}, ""},
		{"an error", Message{Author: System, Kind: KindError, Body: about}, ""},
		{"the agent's reply", Message{Author: Agent, Kind: KindText, Body: about, TurnTaskID: "tsk_1"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for local, want := range map[bool]string{false: tc.want, true: ""} {
				got, err := s.withheld(ctx, []Message{tc.m}, local)
				if err != nil || got[0] != want {
					t.Fatalf("withheld for a local view %v = %q, %v; want %q", local, got, err, want)
				}
			}
		})
	}
}
