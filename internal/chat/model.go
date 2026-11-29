package chat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"agentd/internal/logs"
	"agentd/internal/policy"
)

// ConversationModel is the owner's choice of model for the conversation a turn belongs to.
// For a fork it is the model of the run the fork copies, chosen by code: a transcript is
// replayed only on the model that wrote it. With KeepsModel and LocalOnly it implements
// runner.ModelChooser.
func (s *Service) ConversationModel(ctx context.Context, taskID string) string {
	var model string
	// "" means automatic choice, which is also the safe answer when the read fails.
	_ = s.DB.QueryRowContext(ctx, `SELECT COALESCE(c.model, '') FROM conversations c WHERE c.id = (
		SELECT conversation_id FROM conversation_messages WHERE turn_task_id = ? LIMIT 1)`, taskID).Scan(&model)
	if model != "" {
		return model
	}
	// A failed read leaves "", and forkOpening then refuses a fork whose model is not its source's.
	if source, _, isFork, err := forkSource(ctx, s.DB, taskID); err == nil && isFork {
		_ = s.DB.QueryRowContext(ctx, latestRunModel, source).Scan(&model)
	}
	return model
}

// KeepsModel reports that a fork's run stays on the model it opened on: the engine blocks
// it rather than move the copied transcript to another model.
func (s *Service) KeepsModel(ctx context.Context, taskID string) (bool, error) {
	_, _, isFork, err := forkSource(ctx, s.DB, taskID)
	if isFork {
		return true, nil
	}
	return false, err
}

const (
	// keepsDataHere is true for an assignment, in any status, that keeps its data on this machine.
	keepsDataHere = `json_extract(policy_json, '$.models.local_only')`
	// localOnlyWork reports whether there is such an assignment; localOnlyAssignments lists them.
	localOnlyWork        = `SELECT EXISTS (SELECT 1 FROM assignments WHERE ` + keepsDataHere + `)`
	localOnlyAssignments = `SELECT id, name FROM assignments WHERE ` + keepsDataHere
	// A run's models are the one it is on and the one it was resolved to, which a fallback
	// after an error does not change.
	runModels             = `SELECT DISTINCT model_id, COALESCE(requested_model, model_id) FROM runs WHERE task_id = ?`
	conversationRunModels = `SELECT DISTINCT model_id, COALESCE(requested_model, model_id) FROM runs
		WHERE task_id IN (SELECT turn_task_id FROM conversation_messages WHERE conversation_id = ?)`
	conversationOfTask = `SELECT id FROM conversations WHERE summary_task_id = ?1
		OR id = (SELECT conversation_id FROM conversation_messages WHERE turn_task_id = ?1 LIMIT 1) LIMIT 1`
	parentOfTask = `SELECT COALESCE(parent_task_id, '') FROM tasks WHERE id = ?`

	heldRefusal = "This conversation has run on a local model while some of your work keeps its data on this machine, " +
		"so it stays on local models. Start a new conversation with /new and choose the model there."
	heldBlocked = "This conversation stays on local models and none is available now. " +
		"Bring the local model back, or start a new conversation with /new."
)

// LocalOnly reports whether a task of the chat runs only on local models: while any
// assignment keeps its data on this machine, a turn or summary whose run was on a model
// that may be local stays on local models, and so does a turn or summary not yet started
// in a conversation where a turn ran on one. Such a turn may have read local-only work, and
// the conversation's messages and summary may repeat it. A started task is judged by its
// own run, so a turn on a cloud model that waits for the owner finishes there. A task
// started by a chat task is held when the task that started it ran on a model that may be
// local. A fork is not held here: it runs only on its source's model, and forkOpening
// refuses a question from a local turn to a cloud fork.
func (s *Service) LocalOnly(ctx context.Context, taskID string) (bool, error) {
	return s.localOnly(ctx, s.DB, taskID)
}

func (s *Service) localOnly(ctx context.Context, q querier, taskID string) (bool, error) {
	var builtin sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT a.builtin FROM tasks t JOIN assignments a ON a.id = t.assignment_id WHERE t.id = ?`,
		taskID).Scan(&builtin); err != nil {
		return false, fmt.Errorf("assignment of task %s: %w", taskID, err)
	}
	if builtin.String != ChatKey {
		return false, nil
	}
	// A fork whose source cannot be read is still a fork, and forkOpening refuses it.
	if _, _, isFork, err := forkSource(ctx, q, taskID); isFork || err != nil {
		if isFork {
			return false, nil
		}
		return false, err
	}
	var work bool
	if err := q.QueryRowContext(ctx, localOnlyWork).Scan(&work); err != nil || !work {
		return false, err
	}
	ran, local, err := s.ranLocal(ctx, q, runModels, taskID)
	if err != nil || ran {
		return local, err
	}
	var conv string
	err = q.QueryRowContext(ctx, conversationOfTask, taskID).Scan(&conv)
	if errors.Is(err, sql.ErrNoRows) {
		return s.startedByLocal(ctx, q, taskID)
	}
	if err != nil {
		return false, fmt.Errorf("conversation of task %s: %w", taskID, err)
	}
	_, local, err = s.ranLocal(ctx, q, conversationRunModels, conv)
	return local, err
}

// startedByLocal judges a chat task that is not a turn, a summary or a fork: a helper or a
// follow-up. Its opening is text the task that started it wrote, so it is held when that
// task's run may be local, or cannot be judged. A task that no task started holds only
// what code or the owner wrote.
func (s *Service) startedByLocal(ctx context.Context, q querier, taskID string) (bool, error) {
	var parent string
	if err := q.QueryRowContext(ctx, parentOfTask, taskID).Scan(&parent); err != nil {
		return false, fmt.Errorf("parent of task %s: %w", taskID, err)
	}
	if parent == "" {
		return false, nil
	}
	ran, local, err := s.ranLocal(ctx, q, runModels, parent)
	if err != nil {
		return false, err
	}
	return local || !ran, nil
}

// held reports whether a conversation stays on local models: some assignment keeps its
// data on this machine and a turn of the conversation ran on a model that may be local.
func (s *Service) held(ctx context.Context, q querier, conv string) (bool, error) {
	var work bool
	if err := q.QueryRowContext(ctx, localOnlyWork).Scan(&work); err != nil || !work {
		return false, err
	}
	_, local, err := s.ranLocal(ctx, q, conversationRunModels, conv)
	return local, err
}

// ranLocal reads the models of the runs a query selects: whether there is any run, and
// whether any was on, or was resolved to, a model that may be local.
func (s *Service) ranLocal(ctx context.Context, q querier, query, id string) (ran, local bool, err error) {
	rows, err := q.QueryContext(ctx, query, id)
	if err != nil {
		return false, false, fmt.Errorf("models of the runs of %s: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		var model, requested string
		if err := rows.Scan(&model, &requested); err != nil {
			return false, false, fmt.Errorf("models of the runs of %s: %w", id, err)
		}
		ran = true
		local = local || s.Runner.MayBeLocal(model) || s.Runner.MayBeLocal(requested)
	}
	return ran, local, rows.Err()
}

// SetConversationModel records the owner's choice of model for a conversation, from its
// next turn. The conversation is rebuilt from stored messages each turn, so no provider's
// private data crosses to another. A conversation that stays on local models refuses a
// choice that is not local: its messages are not sent to a cloud model.
func (s *Service) SetConversationModel(ctx context.Context, conv, value, by string) (string, error) {
	choice, err := s.Runner.Choice(value)
	if err != nil {
		return "", err
	}
	chatAsg, err := s.ChatAssignment(ctx)
	if err != nil {
		return "", err
	}
	a, err := s.Assignments.Get(ctx, chatAsg)
	if err != nil {
		return "", err
	}
	warning := ""
	if choice != "" {
		if strings.Contains(s.Runner.Describe(choice), "not mapped") {
			return "", fmt.Errorf("tier %q is not mapped to a model", choice)
		}
		local := strings.HasSuffix(s.Runner.Describe(choice), "(local)")
		if a.Policy.Models.LocalOnly && !local {
			return "", errors.New("the conversation is limited to local models by the chat's policy")
		}
		if !local {
			held, err := s.held(ctx, s.DB, conv)
			if err != nil {
				return "", err
			}
			if held {
				return "", errors.New(heldRefusal) //nolint:staticcheck // ST1005: the text is the two-sentence message the owner reads, shown as written
			}
		}
		if s.Runner.Egress(s.Runner.ModelID, choice) {
			warning = " This sends the conversation, and what agentd tells it about your work, to a cloud provider."
		}
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE conversations SET model = NULLIF(?, '') WHERE id = ?`, choice, conv)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	if err := logs.Record(ctx, s.DB, s.Now(), chatAsg, by, "chat.model_set", conv, map[string]string{"model": choice}); err != nil {
		return "", err
	}
	if choice == "" {
		return "This conversation chooses its model automatically again (the fast tier).", nil
	}
	return "This conversation uses " + s.Runner.Describe(choice) + " from its next reply." + warning, nil
}

func (s *Service) cmdModel(ctx context.Context, c call) (string, error) {
	by := "owner:" + c.channel
	switch {
	case len(c.args) == 0:
		c.from()
		var b strings.Builder
		var current string
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(model, '') FROM conversations WHERE id = ?`, c.conv).Scan(&current); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("model of conversation %s: %w", c.conv, err)
		}
		if current == "" {
			fmt.Fprintf(&b, "This conversation: automatic (fast tier: %s)\n", s.Runner.Describe("fast"))
		} else {
			fmt.Fprintf(&b, "This conversation: %s (your choice)\n", s.Runner.Describe(current))
		}
		held, err := s.held(ctx, s.DB, c.conv)
		if err != nil {
			return "", err
		}
		if held {
			b.WriteString("It stays on local models: it has run on one while some of your work keeps its data on this machine.")
			if current != "" && !strings.HasSuffix(s.Runner.Describe(current), "(local)") {
				b.WriteString(" Your choice of " + current + " is not used.")
			}
			b.WriteString(" /new starts a conversation that can use a cloud model.\n")
		}
		b.WriteString("Models:\n")
		for i, m := range s.Runner.Catalogue() {
			where := "cloud"
			if m.Local {
				where = "local"
			}
			line := "  " + m.ID
			if m.Alias != "" {
				line += " (" + m.Alias + ")"
			}
			line += ", " + where
			if i == 0 {
				line += ", default"
			}
			b.WriteString(line + "\n")
		}
		for _, tier := range policy.Tiers {
			fmt.Fprintf(&b, "  tier %s: %s\n", tier, s.Runner.Describe(tier))
		}
		b.WriteString("Change it with /model <model or tier>, /model auto, or /model <task-id> <model or tier>.")
		return b.String(), nil
	case len(c.args) == 1:
		c.from()
		return s.SetConversationModel(ctx, c.conv, c.args[0], by)
	case len(c.args) == 2 && strings.HasPrefix(c.args[0], "tsk_"):
		if err := s.fromTask(ctx, c, c.args[0]); err != nil {
			return "", err
		}
		return s.Runner.SetTaskModel(ctx, c.args[0], c.args[1], by)
	}
	return "", errors.New("usage: /model, /model <model or tier or auto>, or /model <task-id> <model or tier or auto>")
}
