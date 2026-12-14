package chat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"agentd/internal/logs"
	"agentd/internal/tools"
)

// ProfileLimit is the most bytes the owner profile may hold.
const ProfileLimit = 4 << 10

const profileKey = "owner_profile"

// Profile is the owner's profile: their preferences for how the chat talks with them.
// It is "" when none was set.
func Profile(ctx context.Context, q querier) (string, error) {
	var text string
	err := q.QueryRowContext(ctx, `SELECT value FROM system_state WHERE key = ?`, profileKey).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read owner profile: %w", err)
	}
	return text, nil
}

// CheckProfile refuses a profile that is not UTF-8 text or is longer than ProfileLimit.
func CheckProfile(text string) error {
	if !utf8.ValidString(text) {
		return errors.New("the profile is not valid UTF-8 text")
	}
	for i, r := range text {
		if tools.Hidden(r) && r != '\u200d' && r != '\u200c' {
			return fmt.Errorf("the profile holds an invisible or control character (U+%04X at byte %d); remove it", r, i)
		}
	}
	if len(text) > ProfileLimit {
		return fmt.Errorf("the profile is %d bytes; the limit is %d", len(text), ProfileLimit)
	}
	return nil
}

// SetProfileTx replaces the owner profile and records who replaced it, in tx.
func SetProfileTx(ctx context.Context, tx *sql.Tx, now time.Time, text, by string) error {
	if err := CheckProfile(text); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO system_state (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		profileKey, text, now.UnixMilli()); err != nil {
		return fmt.Errorf("set owner profile: %w", err)
	}
	return logs.Record(ctx, tx, now, "", by, "owner_profile.updated", profileKey, map[string]any{"by": by, "bytes": len(text)})
}
