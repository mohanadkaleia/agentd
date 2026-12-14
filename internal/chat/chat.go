// Package chat is the owner's conversation with agentd. Each owner message becomes one
// turn: an ordinary task of the built-in chat assignment, so turns are leased,
// checkpointed, budgeted and audited like any other work. The package never calls a model
// itself.
package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"agentd/internal/assignments"
	"agentd/internal/ids"
	"agentd/internal/logs"
	"agentd/internal/policy"
	"agentd/internal/runner"
	"agentd/internal/tasks"
	"agentd/internal/tools"
)

const ChatKey = "chat"

// turnOrigin starts the origin key of a task that replies to the owner in a conversation.
const turnOrigin = "chat:"

const (
	Owner  = "owner"
	Agent  = "agent"
	System = "system"
)

const (
	KindText   = "text"
	KindError  = "error"
	KindNotice = "notice"
)

var (
	ErrNotFound = errors.New("conversation not found")
	ErrEmpty    = errors.New("message is empty")
	ErrNoTurn   = errors.New("no turn is running in this conversation")
)

const maxMessageBytes = 64 << 10

type Service struct {
	DB          *sql.DB
	Tasks       *tasks.Store
	Assignments *assignments.Store
	Runner      *runner.Runner
	Now         func() time.Time
	// PromptDir holds the owner's identity.md, which replaces the default identity; empty uses the default.
	PromptDir string
	// Phone is whether notifications reach the owner's phone; set once at startup.
	Phone bool
	// Wake tells the interactive worker in this process that a turn is ready.
	Wake func()
	// Edit applies an owner-edited version of a pending proposal (approval id, new arguments).
	Edit func(ctx context.Context, approvalID string, args json.RawMessage, by string) (string, error)

	hub    hub
	deltas deltas

	Window         int
	WindowBytes    int
	SummarizeBatch int
	TurnSteps      int
}

type Message struct {
	ID             string          `json:"id"`
	ConversationID string          `json:"conversation_id"`
	Seq            int64           `json:"seq"`
	Author         string          `json:"author"`
	Kind           string          `json:"kind"`
	Body           json.RawMessage `json:"body"`
	RefKind        string          `json:"ref_kind,omitempty"`
	RefID          string          `json:"ref_id,omitempty"`
	Channel        string          `json:"channel,omitempty"`
	ClientMsgID    string          `json:"client_msg_id,omitempty"`
	TurnTaskID     string          `json:"turn_task_id,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	// Status is a card's current status, read from its source when the message is read.
	Status string `json:"status,omitempty"`
}

// Text is the body of text, error, notice and command result messages.
type Text struct {
	Text    string `json:"text"`
	ReplyTo string `json:"reply_to,omitempty"`
	Failed  bool   `json:"failed,omitempty"`
	// Sources is set on a command's result and on the owner's line that asked for it. A
	// message without it was stored before sources were recorded: what it holds is unknown.
	Sources *Sources `json:"sources,omitempty"`
}

// Sources are the assignments a command's line and result may hold details of, and the
// tasks of the cards it acted on. They are recorded when the command runs and judged when
// a model reads the conversation, so work made local-only later is still withheld. An
// empty list means the text holds no details of any assignment.
type Sources struct {
	Assignments []string `json:"assignments"`
	Tasks       []string `json:"tasks,omitempty"`
}

// add records an assignment and a task; with neither, that there is none to record, which
// makes Assignments an empty list and not nil.
func (src *Sources) add(assignment, task string) {
	if src.Assignments == nil {
		src.Assignments = []string{}
	}
	if assignment != "" && !slices.Contains(src.Assignments, assignment) {
		src.Assignments = append(src.Assignments, assignment)
	}
	if task != "" && !slices.Contains(src.Tasks, task) {
		src.Tasks = append(src.Tasks, task)
	}
}

// cardSources are the sources of a reply to a card: the card's assignment and task.
func cardSources(card Message) *Sources {
	c, src := card.Card(), &Sources{}
	src.add(c.AssignmentID, c.TaskID)
	return src
}

func (m Message) Text() string {
	var t Text
	_ = json.Unmarshal(m.Body, &t) // body_json is written by agentd and checked valid; a body of another kind reads as empty text
	return t.Text
}

// ProposeTools draft changes the owner must approve; PauseTool narrows and runs at once.
var ProposeTools = []string{"propose_assignment", "propose_policy", "propose_schedule", "propose_route", "propose_task", "propose_resume", "propose_profile"}

const PauseTool = "pause_assignment"

func ChatPolicy() policy.Policy {
	rules := map[string]policy.Rule{PauseTool: {Mode: policy.Allow}, ForwardTool: {Mode: policy.Allow}}
	for _, name := range ReadTools {
		rules[name] = policy.Rule{Mode: policy.Allow}
	}
	for _, name := range ProposeTools {
		rules[name] = policy.Rule{Mode: policy.RequireApproval}
	}
	return policy.Policy{Tools: rules,
		Limits: policy.Limits{MaxLLMSpendUSD: 5, BudgetPeriod: policy.Duration{Duration: 720 * time.Hour}}}
}

// ChatAssignment returns the id of the built-in assignment that runs conversation turns,
// creating it the first time.
func (s *Service) ChatAssignment(ctx context.Context) (string, error) {
	return s.Assignments.EnsureBuiltin(ctx, ChatKey, assignments.NewResponsibility{
		Name:      ChatKey,
		Objective: "Talk with the owner: answer questions about agentd's work from its records, and propose new work for the owner to confirm.",
		Policy:    ChatPolicy(),
		Notifications: assignments.NotificationPolicy{MinSeverity: assignments.SeverityAttention,
			DedupWindow: policy.Duration{Duration: 24 * time.Hour}, MaxPerDay: 10},
	})
}

func (s *Service) NewConversation(ctx context.Context, title string) (string, error) {
	id := ids.New("cnv")
	now := s.Now().UnixMilli()
	_, err := s.DB.ExecContext(ctx, `INSERT INTO conversations (id, title, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		id, title, now, now)
	return id, err
}

// Default returns the most recently used open conversation, starting one if there is none.
func (s *Service) Default(ctx context.Context) (string, error) {
	var id string
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM conversations WHERE status = 'open'
		ORDER BY updated_at DESC, rowid DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return s.NewConversation(ctx, "")
	}
	return id, err
}

type Post struct {
	ConversationID string
	Text           string
	Channel        string
	ClientMsgID    string
	// ReplyTo is the message this one answers, such as an approval card.
	ReplyTo string
}

// shortcuts are the only plain replies code applies to an approval card. Anything else is an
// ordinary message.
var shortcuts = map[string]bool{"approve": true, "yes": true, "reject": false, "no": false}

// Post stores an owner message and, in the same transaction, the turn that will answer
// it. Posting the same ClientMsgID again returns the stored message and makes no new turn.
// A message sent while a turn runs joins the next turn, which starts when that one ends.
func (s *Service) Post(ctx context.Context, p Post) (Message, error) {
	text := strings.TrimSpace(p.Text)
	if text == "" {
		return Message{}, ErrEmpty
	}
	if len(text) > maxMessageBytes {
		return Message{}, fmt.Errorf("message is %d bytes; the limit is %d", len(text), maxMessageBytes)
	}
	if strings.HasPrefix(text, "/") {
		return s.direct(ctx, p, text, func(ctx context.Context) (string, *Sources, error) {
			return s.command(ctx, p.ConversationID, p.Channel, text)
		})
	}
	if p.ReplyTo != "" {
		card, err := messageBy(ctx, s.DB, `id = ? AND conversation_id = ?`, p.ReplyTo, p.ConversationID)
		approve, ok := shortcuts[strings.ToLower(strings.Trim(text, " .!"))]
		switch {
		case err == nil && card.Kind == KindQuestion:
			return s.direct(ctx, p, text, func(ctx context.Context) (string, *Sources, error) {
				out, err := s.answer(ctx, card.RefID, text, p.Channel)
				return out, cardSources(card), err
			})
		case err == nil && ok && (card.Kind == KindApproval || card.Kind == KindProposal):
			return s.direct(ctx, p, text, func(ctx context.Context) (string, *Sources, error) {
				out, err := s.Decide(ctx, p.ConversationID, card.RefID, approve, p.Channel)
				return out, cardSources(card), err
			})
		}
	}
	chatAsg, err := s.ChatAssignment(ctx)
	if err != nil {
		return Message{}, err
	}
	now := s.Now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if p.ClientMsgID != "" {
		if m, err := messageBy(ctx, tx, `conversation_id = ? AND client_msg_id = ?`, p.ConversationID, p.ClientMsgID); err == nil {
			return m, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return Message{}, err
		}
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM conversations WHERE id = ?`, p.ConversationID).Scan(&exists); err != nil {
		return Message{}, err
	}
	if exists == 0 {
		return Message{}, ErrNotFound
	}
	m := Message{ID: ids.New("msg"), ConversationID: p.ConversationID, Author: Owner, Kind: KindText,
		Body: reply(text, p.ReplyTo), Channel: p.Channel, ClientMsgID: p.ClientMsgID, CreatedAt: now}
	turn, parked, err := s.turnFor(ctx, tx, chatAsg, m)
	if err != nil {
		return Message{}, err
	}
	m.TurnTaskID = turn
	if m.Seq, err = insert(ctx, tx, m); err != nil {
		return Message{}, err
	}
	if parked {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'waiting_event', updated_at = ? WHERE id = ?`,
			now.UnixMilli(), turn); err != nil {
			return Message{}, err
		}
	}
	if err := logs.Record(ctx, tx, now, chatAsg, "owner", "chat.message_received", m.ID,
		map[string]any{"conversation": m.ConversationID, "channel": m.Channel, "bytes": len(text)}); err != nil {
		return Message{}, err
	}
	if err := s.explainWait(ctx, tx, chatAsg, m.ConversationID); err != nil {
		return Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return Message{}, err
	}
	s.changed()
	if s.Wake != nil {
		s.Wake()
	}
	return m, nil
}

// direct stores an owner message that code answers without a turn (a slash command or a
// reply to a card), runs it, and stores the result. The result and the owner's message
// record the same sources; when the command did not say what it read, neither records any.
func (s *Service) direct(ctx context.Context, p Post, text string, run func(context.Context) (string, *Sources, error)) (Message, error) {
	now := s.Now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if p.ClientMsgID != "" {
		if m, err := messageBy(ctx, tx, `conversation_id = ? AND client_msg_id = ?`, p.ConversationID, p.ClientMsgID); err == nil {
			return m, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return Message{}, err
		}
	}
	m := Message{ID: ids.New("msg"), ConversationID: p.ConversationID, Author: Owner, Kind: KindText,
		Body: reply(text, p.ReplyTo), Channel: p.Channel, ClientMsgID: p.ClientMsgID, CreatedAt: now}
	if m.Seq, err = insert(ctx, tx, m); err != nil {
		return Message{}, err
	}
	if m.Seq == 0 {
		return Message{}, ErrNotFound
	}
	if err := logs.Record(ctx, tx, now, "", "owner", "chat.command_received", m.ID,
		map[string]any{"conversation": m.ConversationID, "channel": m.Channel}); err != nil {
		return Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return Message{}, err
	}
	s.changed()
	out, src, runErr := run(ctx)
	result := Text{Text: out, Sources: src}
	if runErr != nil {
		result.Text, result.Failed = runErr.Error(), true
	}
	b, _ := json.Marshal(result)
	tx, err = s.DB.BeginTx(ctx, nil)
	if err != nil {
		return m, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; on error paths the original error is returned
	if _, err := insert(ctx, tx, Message{ID: ids.New("msg"), ConversationID: m.ConversationID, Author: System,
		Kind: KindCommandResult, Body: b, Channel: m.Channel, CreatedAt: s.Now()}); err != nil {
		return m, err
	}
	if src != nil {
		asked, _ := json.Marshal(Text{Text: text, ReplyTo: p.ReplyTo, Sources: src})
		if _, err := tx.ExecContext(ctx, `UPDATE conversation_messages SET body_json = ? WHERE id = ?`, string(asked), m.ID); err != nil {
			return m, fmt.Errorf("record the sources of message %s: %w", m.ID, err)
		}
		m.Body = asked
	}
	if err := tx.Commit(); err != nil {
		return m, err
	}
	s.changed()
	return m, nil
}

func reply(text, to string) json.RawMessage {
	b, _ := json.Marshal(Text{Text: text, ReplyTo: to})
	return b
}

// turnFor picks the turn a new owner message belongs to: a turn that has not started yet,
// or a new one, parked when another turn of this conversation is still open. A turn waiting
// for the owner's decision on a card does not hold up the conversation.
func (s *Service) turnFor(ctx context.Context, tx *sql.Tx, chatAsg string, m Message) (string, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.id, EXISTS (SELECT 1 FROM runs r WHERE r.task_id = t.id)
		FROM tasks t WHERE t.id IN (SELECT DISTINCT turn_task_id FROM conversation_messages
			WHERE conversation_id = ? AND author = 'owner')
		AND t.status NOT IN ('completed', 'blocked', 'cancelled', 'waiting_approval') ORDER BY t.created_at, t.rowid`, m.ConversationID)
	if err != nil {
		return "", false, err
	}
	var open int
	var queued string
	for rows.Next() {
		var id string
		var started bool
		if err := rows.Scan(&id, &started); err != nil {
			rows.Close()
			return "", false, err
		}
		open++
		if !started && queued == "" {
			queued = id
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	if queued != "" {
		return queued, false, nil
	}
	steps := s.TurnSteps
	if steps == 0 {
		steps = 8
	}
	id, err := s.Tasks.CreateTx(ctx, tx, tasks.NewTask{AssignmentID: chatAsg, OriginKey: turnOrigin + m.ID,
		Title: "Reply in conversation", Objective: "Reply to the owner's latest message.",
		Priority: tasks.PriorityInteractive, MaxSteps: steps, ModelTier: "fast"})
	return id, open > 0, err
}

// Cancel stops the conversation's current turn and any fork it is waiting on. Messages
// already stored stay; the next queued turn, if any, starts.
func (s *Service) Cancel(ctx context.Context, conversationID, actor string) error {
	var id string
	err := s.DB.QueryRowContext(ctx, `SELECT t.id FROM tasks t WHERE t.id IN (SELECT DISTINCT turn_task_id
			FROM conversation_messages WHERE conversation_id = ? AND author = 'owner')
		AND t.status NOT IN ('completed', 'blocked', 'cancelled')
		ORDER BY EXISTS (SELECT 1 FROM runs r WHERE r.task_id = t.id) DESC, t.created_at, t.rowid LIMIT 1`, conversationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoTurn
	}
	if err != nil {
		return err
	}
	if err := s.Tasks.Cancel(ctx, id, actor); err != nil && !errors.Is(err, tasks.ErrNotFound) {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM tasks WHERE parent_task_id = ? AND substr(origin_key, 1, ?) = ?
		AND status NOT IN ('completed', 'blocked', 'cancelled')`, id, len(forkOrigin), forkOrigin)
	if err != nil {
		return err
	}
	forks, err := strings1(rows)
	if err != nil {
		return err
	}
	for _, fork := range forks {
		if err := s.Tasks.Cancel(ctx, fork, actor); err != nil && !errors.Is(err, tasks.ErrNotFound) {
			return err
		}
	}
	if s.Wake != nil {
		s.Wake()
	}
	return nil
}

// Messages returns up to limit messages after a sequence number, oldest first.
func (s *Service) Messages(ctx context.Context, conversationID string, after int64, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 100
	}
	msgs, err := messages(ctx, s.DB, `conversation_id = ? AND seq > ? ORDER BY seq LIMIT ?`, conversationID, after, limit)
	if err != nil {
		return nil, err
	}
	return msgs, s.live(ctx, msgs)
}

// MarkRead records the last message a channel has shown, so each client can show what is new.
func (s *Service) MarkRead(ctx context.Context, conversationID, channel string, seq int64) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO conversation_reads (conversation_id, channel, seen_seq, updated_at)
		VALUES (?, ?, ?, ?) ON CONFLICT (conversation_id, channel) DO UPDATE
		SET seen_seq = max(seen_seq, excluded.seen_seq), updated_at = excluded.updated_at`,
		conversationID, channel, seq, s.Now().UnixMilli())
	return err
}

func (s *Service) LastRead(ctx context.Context, conversationID, channel string) (int64, error) {
	var seq int64
	err := s.DB.QueryRowContext(ctx, `SELECT seen_seq FROM conversation_reads WHERE conversation_id = ? AND channel = ?`,
		conversationID, channel).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

func body(text string) json.RawMessage {
	b, _ := json.Marshal(Text{Text: text})
	return b
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func insert(ctx context.Context, tx *sql.Tx, m Message) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `INSERT INTO conversation_messages (id, conversation_id, seq, author, kind, body_json,
		ref_kind, ref_id, channel, client_msg_id, turn_task_id, created_at)
		VALUES (?, ?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM conversation_messages WHERE conversation_id = ?),
			?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''), ?)
		ON CONFLICT DO NOTHING RETURNING seq`,
		m.ID, m.ConversationID, m.ConversationID, m.Author, m.Kind, string(m.Body), m.RefKind, m.RefID, m.Channel,
		m.ClientMsgID, m.TurnTaskID, m.CreatedAt.UnixMilli()).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE conversations SET updated_at = ? WHERE id = ?`, m.CreatedAt.UnixMilli(), m.ConversationID)
	return seq, err
}

const messageColumns = `id, conversation_id, seq, author, kind, body_json, COALESCE(ref_kind, ''), COALESCE(ref_id, ''),
	channel, COALESCE(client_msg_id, ''), COALESCE(turn_task_id, ''), created_at`

func scan(row interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var body string
	var at int64
	err := row.Scan(&m.ID, &m.ConversationID, &m.Seq, &m.Author, &m.Kind, &body, &m.RefKind, &m.RefID,
		&m.Channel, &m.ClientMsgID, &m.TurnTaskID, &at)
	m.Body, m.CreatedAt = json.RawMessage(body), time.UnixMilli(at)
	if err == nil {
		m.Body = scrubStored(m)
	}
	return m, err
}

// scrubStored redacts secrets again in the agent's replies and in text agentd wrote from
// what a task, tool or command said, so a message stored before that text was scrubbed is
// shown scrubbed. Field names match in any case, as the cards decode them. The owner's
// messages, approval and proposal cards and a question's choices, which are sent back word
// for word as the answer, are shown as stored.
func scrubStored(m Message) json.RawMessage {
	var fields []string
	switch {
	case m.Author == Agent && m.Kind == KindText:
		fields = []string{"text"}
	case m.Author != System:
		return m.Body
	case m.Kind == KindNotification, m.Kind == KindReport, m.Kind == KindQuestion:
		fields = []string{"title", "text"}
	case m.Kind == KindCommandResult, m.Kind == KindError, m.Kind == KindNotice:
		fields = []string{"text"}
	default:
		return m.Body
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(m.Body, &body); err != nil {
		return m.Body // body_json is checked valid when stored; a body that is not an object holds no text field
	}
	changed := false
	for key, value := range body {
		var text string
		if !slices.ContainsFunc(fields, func(f string) bool { return strings.EqualFold(f, key) }) ||
			json.Unmarshal(value, &text) != nil {
			continue
		}
		if clean := tools.Scrub(text); clean != text {
			body[key], _ = json.Marshal(clean) // a string always encodes
			changed = true
		}
	}
	if !changed {
		return m.Body
	}
	out, err := json.Marshal(body)
	if err != nil {
		return m.Body // cannot happen: every value is a raw message that decoded
	}
	return out
}

func messageBy(ctx context.Context, q querier, where string, args ...any) (Message, error) {
	return scan(q.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM conversation_messages WHERE `+where, args...))
}

func messages(ctx context.Context, q querier, where string, args ...any) ([]Message, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+messageColumns+` FROM conversation_messages WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
