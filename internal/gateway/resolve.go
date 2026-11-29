package gateway

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"agentd/internal/logs"
	"agentd/internal/state/system"
	"agentd/internal/tools"
)

var ErrNotUnresolved = errors.New("action does not need reconciliation")

type Unresolved struct {
	ID           string
	TaskID       string
	AssignmentID string
	ToolName     string
	Resource     string
	Arguments    string
	Detail       string
}

func (g *Gateway) Resolve(ctx context.Context, actionID string, happened bool, by, note string) error {
	now := g.Now()
	outcome, result := Failed, errorJSON("a person confirmed this action did not take effect: "+note)
	if happened {
		outcome, result = Succeeded, mustJSON(map[string]string{"status": "a person confirmed this action took effect", "note": note})
	}
	tx, err := g.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	var assignmentID string
	err = tx.QueryRowContext(ctx, `UPDATE actions SET status = ?, result_json = ?, updated_at = ?
		WHERE id = ? AND status = 'needs_reconciliation' RETURNING assignment_id`,
		outcome, string(result), now.UnixMilli(), actionID).Scan(&assignmentID)
	if errors.Is(err, sql.ErrNoRows) {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM actions WHERE id = ?`, actionID).Scan(&exists); err != nil {
			return fmt.Errorf("look up action %s: %w", actionID, err)
		}
		if exists == 0 {
			return sql.ErrNoRows
		}
		return ErrNotUnresolved
	}
	if err != nil {
		return err
	}
	if err := logs.Record(ctx, tx, now, assignmentID, by, "action.resolved_"+outcome, actionID, map[string]string{"note": note}); err != nil {
		return err
	}
	return tx.Commit()
}

func (g *Gateway) UnresolvedActions(ctx context.Context, assignmentID string) ([]Unresolved, error) {
	q := `SELECT id, task_id, assignment_id, tool_name, resource, arguments_json, COALESCE(result_json, '')
		FROM actions WHERE status = 'needs_reconciliation'`
	var args []any
	if assignmentID != "" {
		q, args = q+` AND assignment_id = ?`, append(args, assignmentID)
	}
	rows, err := g.DB.QueryContext(ctx, q+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Unresolved
	for rows.Next() {
		var u Unresolved
		if err := rows.Scan(&u.ID, &u.TaskID, &u.AssignmentID, &u.ToolName, &u.Resource, &u.Arguments, &u.Detail); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (u Unresolved) String() string {
	return fmt.Sprintf("%s %s", u.ToolName, u.Resource)
}

// Settled is a task whose unresolved action the provider has now settled.
type Settled struct {
	TaskID   string
	Happened bool
}

// Recheck asks each tool again about actions whose outcome is unknown. Nothing is asked
// while the emergency stop is set.
func (g *Gateway) Recheck(ctx context.Context) ([]Settled, error) {
	if s, err := system.Get(ctx, g.DB); err != nil || s.Halted {
		return nil, err
	}
	rows, err := g.DB.QueryContext(ctx, `SELECT `+actionColumns+` FROM actions
		WHERE status = 'needs_reconciliation' AND updated_at <= ? ORDER BY updated_at, id LIMIT 10`,
		g.Now().Add(-g.RecheckEvery).UnixMilli())
	if err != nil {
		return nil, err
	}
	var due []Action
	for rows.Next() {
		a, err := scanAction(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var confirmed []Settled
	for _, a := range due {
		finding, res := tools.Unknown, tools.Result{}
		if tool, ok := g.Tools.Lookup(a.ToolName); ok {
			res, finding, err = tool.Reconcile(ctx, g.invocation(a))
			if ctx.Err() != nil {
				return confirmed, ctx.Err()
			}
			if err != nil {
				finding = tools.Unknown
			}
		}
		if finding == tools.Happened || finding == tools.NotHappened {
			var err error
			if finding == tools.Happened {
				_, err = g.finish(ctx, &a, NeedsReconciliation, Succeeded, res.Output, res.ExternalID)
			} else {
				_, err = g.finish(ctx, &a, NeedsReconciliation, Failed, errorJSON("the provider confirmed this did not happen"), "")
			}
			if err == nil {
				confirmed = append(confirmed, Settled{TaskID: a.TaskID, Happened: finding == tools.Happened})
				continue
			}
			if !errors.Is(err, ErrConflict) {
				return confirmed, err
			}
			continue
		}
		if _, err := g.DB.ExecContext(ctx, `UPDATE actions SET updated_at = ? WHERE id = ? AND status = 'needs_reconciliation'`,
			g.Now().UnixMilli(), a.ID); err != nil {
			return confirmed, err
		}
	}
	return confirmed, nil
}
