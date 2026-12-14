package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"agentd/internal/chat"
)

const profileUsage = "usage: agentd profile | agentd profile set FILE|-"

// profileCommand prints the owner profile, or replaces it from a file or standard input
// through the same code an approved profile draft uses.
func profileCommand(ctx context.Context, db *sql.DB, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 {
		text, err := chat.Profile(ctx, db)
		if err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			_, err = fmt.Fprintln(out, "No profile yet.")
			return err
		}
		_, err = fmt.Fprintln(out, sanitize(strings.TrimRight(text, "\n")))
		return err
	}
	if len(args) != 2 || args[0] != "set" {
		return &exitError{code: 2, msg: profileUsage}
	}
	text, err := readProfile(args[1], in)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if err := chat.SetProfileTx(ctx, tx, time.Now(), text, "owner"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save owner profile: %w", err)
	}
	_, err = fmt.Fprintln(out, "Profile saved. The chat uses it from the next conversation on.")
	return err
}

// readProfile reads at most one byte more than the limit, so a longer file is refused
// without being read whole.
func readProfile(name string, in io.Reader) (string, error) {
	if name != "-" {
		f, err := os.Open(name) //nolint:gosec // the profile file is one the owner named on the command line
		if err != nil {
			return "", err
		}
		defer f.Close()
		in = f
	}
	raw, err := io.ReadAll(io.LimitReader(in, chat.ProfileLimit+1))
	if err != nil {
		return "", fmt.Errorf("read profile %s: %w", name, err)
	}
	return string(raw), nil
}
