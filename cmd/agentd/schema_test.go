package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"agentd/internal/testutil"
)

func TestServeStopsWhenANewerBuildMigrates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := testutil.Open(t, testutil.DBPath(t))
	stopped := make(chan string, 1)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	go watchSchema(ctx, db, 10*time.Millisecond, quiet, func(v string) { stopped <- v })
	select {
	case v := <-stopped:
		t.Fatalf("stopped on %q before a newer build migrated", v)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations VALUES ('999_future.sql', 0)`); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-stopped:
		if v != "999_future.sql" {
			t.Fatalf("stopped on %q, want 999_future.sql", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serving did not stop after a newer build migrated the database")
	}
}
