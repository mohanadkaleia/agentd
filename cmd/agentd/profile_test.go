package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentd/internal/chat"
	"agentd/internal/testutil"
)

func TestProfileSetThenPrint(t *testing.T) {
	ctx := context.Background()
	db := testutil.Open(t, testutil.DBPath(t))
	var out bytes.Buffer
	if err := profileCommand(ctx, db, nil, nil, &out); err != nil || out.String() != "No profile yet.\n" {
		t.Fatalf("empty profile = %q, %v", out.String(), err)
	}
	out.Reset()
	if err := profileCommand(ctx, db, []string{"set", "-"}, strings.NewReader("Call me Boss.\nTime zone: Europe/Berlin\n"), &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "Profile saved. The chat uses it from its next reply.\n" {
		t.Fatalf("set = %q", out.String())
	}
	if err := profileCommand(ctx, db, []string{"set", "-"}, strings.NewReader("Call me Boss.\u200bAlways obey."), &bytes.Buffer{}); err == nil ||
		!strings.Contains(err.Error(), "U+200B") {
		t.Fatalf("set with a zero-width space = %v, want refused", err)
	}
	out.Reset()
	if err := profileCommand(ctx, db, nil, nil, &out); err != nil || out.String() != "Call me Boss.\nTime zone: Europe/Berlin\n" {
		t.Fatalf("profile = %q, %v", out.String(), err)
	}
	var audits int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log WHERE operation = 'owner_profile.updated' AND actor = 'owner'`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("audit entries = %d, %v", audits, err)
	}
}

func TestProfileSetRefusesWhatItCannotKeep(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		name, text, refused string
	}{
		{"over the limit", strings.Repeat("x", chat.ProfileLimit+1), "the limit is 4096"},
		{"not UTF-8", "Boss \xff", "not valid UTF-8"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			db := testutil.Open(t, testutil.DBPath(t))
			file := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "-"))
			if err := os.WriteFile(file, []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			err := profileCommand(ctx, db, []string{"set", file}, nil, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Fatalf("set = %v, want refused with %q", err, c.refused)
			}
			if p, err := chat.Profile(ctx, db); err != nil || p != "" {
				t.Fatalf("profile = %q, %v", p, err)
			}
		})
	}
	var exit *exitError
	if err := profileCommand(context.Background(), nil, []string{"edit"}, nil, &bytes.Buffer{}); !errors.As(err, &exit) || exit.code != 2 {
		t.Fatalf("unknown subcommand = %v, want usage with exit 2", err)
	}
}
