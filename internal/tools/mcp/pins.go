package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agentd/internal/assignments"
	"agentd/internal/llm"
	"agentd/internal/logs"
	"agentd/internal/notify"
	"agentd/internal/tools"
)

const (
	StatusNew      = "new"
	StatusAccepted = "accepted"
	StatusChanged  = "changed"
	StatusRemoved  = "removed"
)

var (
	ErrHashMismatch     = errors.New("the tool's definition changed since it was shown; review it again")
	ErrHiddenCharacters = errors.New("its input schema holds hidden characters, so it cannot be accepted")
)

// Definition is a server's tool exactly as it described it, before any truncation or
// cleaning for the prompt. Its hash is what the owner accepts.
type Definition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations json.RawMessage `json:"annotations,omitempty"`
}

type Pin struct {
	Server       string          `json:"server"`
	Tool         string          `json:"tool"`
	Status       string          `json:"status"`
	Hash         string          `json:"definition_hash"`
	Definition   json.RawMessage `json:"definition"`
	AcceptedHash string          `json:"accepted_hash,omitempty"`
	Accepted     json.RawMessage `json:"accepted_definition,omitempty"`
	AcceptedAt   *time.Time      `json:"accepted_at,omitempty"`
	AcceptedBy   string          `json:"accepted_by,omitempty"`
	ChangedAt    time.Time       `json:"changed_at"`
	// Refused says where the input schema holds a hidden character; such a tool cannot be accepted.
	Refused string `json:"refused,omitempty"`

	Description         string `json:"description_visible"`
	AcceptedDescription string `json:"accepted_description_visible,omitempty"`
}

func definitionOf(t *mcp.Tool) (Definition, string, error) {
	schema, err := canonical(t.InputSchema)
	if err != nil {
		return Definition{}, "", err
	}
	d := Definition{Name: t.Name, Description: t.Description, InputSchema: schema}
	if t.Annotations != nil {
		if d.Annotations, err = canonical(t.Annotations); err != nil {
			return Definition{}, "", err
		}
	}
	body, err := canonical(d)
	if err != nil {
		return Definition{}, "", err
	}
	sum := sha256.Sum256(body)
	return d, hex.EncodeToString(sum[:]), nil
}

func canonical(v any) (json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	return json.Marshal(generic)
}

// clean removes control characters, line and paragraph separators, and the invisible Unicode
// characters (format characters such as tags, bidi overrides, joiners and soft hyphens;
// variation selectors; other default-ignorable code points such as Hangul fillers) that can
// hide text from a human reviewer but not from a model.
func clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if hidden(r) {
			return -1
		}
		return r
	}, s)
	return truncate(s, limit)
}

// Visible shows every hidden character as an escape, so a reviewer sees what a model would.
func Visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		if hidden(r) {
			fmt.Fprintf(&b, "\\u{%X}", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hidden(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return tools.LineBreaker(r) || unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) ||
		r >= 0xE0000 && r <= 0xE0FFF
}

func cleanSchema(raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var walk func(any) any
	walk = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			for k, inner := range v {
				if s, ok := inner.(string); ok && (k == "description" || k == "title") {
					v[k] = clean(s, 500)
				} else {
					v[k] = walk(inner)
				}
			}
		case []any:
			for i := range v {
				v[i] = walk(v[i])
			}
		}
		return v
	}
	return json.Marshal(walk(v))
}

// hiddenInSchema says where a schema holds a hidden character outside a description or
// title (those are cleaned before a model sees them), or "" when it holds none. Keys are
// visited in order, so the answer is stable.
func hiddenInSchema(raw json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return ""
	}
	var walk func(any) string
	walk = func(v any) string {
		switch v := v.(type) {
		case string:
			if strings.ContainsFunc(v, hiddenInSchemaText) {
				return "value " + excerpt(v)
			}
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				if strings.ContainsFunc(k, hiddenInSchemaText) {
					return "property name " + excerpt(k)
				}
				if _, ok := v[k].(string); ok && (k == "description" || k == "title") {
					continue
				}
				if why := walk(v[k]); why != "" {
					return why
				}
			}
		case []any:
			for _, inner := range v {
				if why := walk(inner); why != "" {
					return why
				}
			}
		}
		return ""
	}
	return walk(v)
}

// excerpt quotes s on one line, escaping quotes, backslashes, line breaks and hidden
// characters, cut to 40 characters that start shortly before the first hidden one.
func excerpt(s string) string {
	r := []rune(s)
	start := max(slices.IndexFunc(r, hiddenInSchemaText)-20, 0)
	end := min(start+40, len(r))
	out := `"` + Visible(quoted.Replace(string(r[start:end]))) + `"`
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

var quoted = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)

// hiddenInSchemaText is hidden, except that a carriage return is ordinary in a schema (a
// pattern such as ^[^\r\n]*$, or a default with Windows line endings).
func hiddenInSchemaText(r rune) bool {
	return r != '\r' && hidden(r)
}

// refusal says where a stored definition's input schema holds a hidden character.
func refusal(raw json.RawMessage) string {
	var d Definition
	if len(raw) == 0 || json.Unmarshal(raw, &d) != nil {
		return ""
	}
	return hiddenInSchema(d.InputSchema)
}

type store struct {
	db     *sql.DB
	now    func() time.Time
	outbox *notify.Outbox
}

func newStore(db *sql.DB, now func() time.Time) *store {
	a := &assignments.Store{DB: db, Now: now}
	return &store{db: db, now: now, outbox: &notify.Outbox{DB: db, Assignments: a, Now: now}}
}

// listed is one tool as the server lists it: def as sent, which hash covers, and shown,
// the cleaned definition a model may see.
type listed struct {
	def     Definition
	shown   llm.ToolDefinition
	hash    string
	refused string
}

// sync records what the server lists now and returns the tools that need the owner's review.
func (st *store) sync(ctx context.Context, server, instructions string, tools map[string]listed) ([]string, error) {
	now := st.now()
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }() // a no-op once the transaction commits
	if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_servers (server, instructions, seen_at) VALUES (?, ?, ?)
		ON CONFLICT (server) DO UPDATE SET instructions = excluded.instructions, seen_at = excluded.seen_at`,
		server, instructions, now.UnixMilli()); err != nil {
		return nil, err
	}
	known := map[string]Pin{}
	rows, err := tx.QueryContext(ctx, `SELECT tool, status, definition_hash, COALESCE(accepted_hash, '') FROM mcp_tools WHERE server = ?`, server)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p Pin
		if err := rows.Scan(&p.Tool, &p.Status, &p.Hash, &p.AcceptedHash); err != nil {
			rows.Close()
			return nil, err
		}
		known[p.Tool] = p
	}
	rows.Close()

	var review []string
	for name, l := range tools {
		body, _ := json.Marshal(l.def)
		old, seen := known[name]
		status := StatusNew
		if old.AcceptedHash == l.hash {
			status = StatusAccepted
		} else if old.AcceptedHash != "" {
			status = StatusChanged
		}
		if status != StatusAccepted || l.refused != "" {
			review = append(review, name)
		}
		switch {
		case !seen:
			_, err = tx.ExecContext(ctx, `INSERT INTO mcp_tools (server, tool, definition_hash, definition_json, status, first_seen_at, changed_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, server, name, l.hash, string(body), status, now.UnixMilli(), now.UnixMilli())
			if err == nil {
				err = logs.Record(ctx, tx, now, "", "mcp", "mcp.tool_seen", server+"__"+name, map[string]string{"server": server, "tool": name, "hash": l.hash})
			}
		case old.Hash != l.hash || old.Status != status:
			_, err = tx.ExecContext(ctx, `UPDATE mcp_tools SET definition_hash = ?, definition_json = ?, status = ?, changed_at = ?
				WHERE server = ? AND tool = ?`, l.hash, string(body), status, now.UnixMilli(), server, name)
			if err == nil && old.Hash != l.hash {
				err = logs.Record(ctx, tx, now, "", "mcp", "mcp.tool_changed", server+"__"+name,
					map[string]string{"server": server, "tool": name, "from": old.Hash, "to": l.hash, "accepted": old.AcceptedHash})
			}
		}
		if err != nil {
			return nil, err
		}
	}
	for name, old := range known {
		if _, still := tools[name]; still || old.Status == StatusRemoved {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mcp_tools SET status = 'removed', changed_at = ? WHERE server = ? AND tool = ?`,
			now.UnixMilli(), server, name); err != nil {
			return nil, err
		}
		if err := logs.Record(ctx, tx, now, "", "mcp", "mcp.tool_removed", server+"__"+name, map[string]string{"server": server, "tool": name}); err != nil {
			return nil, err
		}
	}
	sort.Strings(review)
	return review, tx.Commit()
}

func (st *store) accepted(ctx context.Context, server string) (map[string]string, error) {
	rows, err := st.db.QueryContext(ctx, `SELECT tool, accepted_hash FROM mcp_tools WHERE server = ? AND accepted_hash IS NOT NULL`, server)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var tool, hash string
		if err := rows.Scan(&tool, &hash); err != nil {
			return nil, err
		}
		out[tool] = hash
	}
	return out, rows.Err()
}

// notifyReview tells each assignment whose policy names one of the tools, once per change set.
func (st *store) notifyReview(ctx context.Context, server string, review, local []string, hashes map[string]listed) error {
	if len(review) == 0 {
		return nil
	}
	h := sha256.New()
	for _, name := range review {
		fmt.Fprintf(h, "%s=%s;", name, hashes[name].hash)
	}
	return st.notifyAssignments(ctx, server, local, "mcp-review:"+server+":"+hex.EncodeToString(h.Sum(nil))[:16],
		fmt.Sprintf("Review tools from MCP server %q", server),
		fmt.Sprintf("New, changed or refused: %s. They will not run until you review them: agentd mcp review %s", strings.Join(review, ", "), server))
}

// notifyAssignments notifies every live assignment whose policy names one of the server's
// tools (any of them when tools is nil).
func (st *store) notifyAssignments(ctx context.Context, server string, tools []string, key, title, body string) error {
	rows, err := st.db.QueryContext(ctx, `SELECT id FROM assignments WHERE status IN ('active', 'paused')`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		a, err := st.outbox.Assignments.Get(ctx, id)
		if err != nil {
			return err
		}
		uses := false
		for name := range a.Policy.Tools {
			tool, ok := strings.CutPrefix(name, server+"__")
			if ok && (tools == nil || slices.Contains(tools, tool)) {
				uses = true
				break
			}
		}
		if !uses {
			continue
		}
		if _, err := st.outbox.Notify(ctx, notify.Notification{AssignmentID: id, DedupKey: key, Severity: assignments.SeverityAction,
			Title: title, Body: body}); err != nil {
			return err
		}
	}
	return nil
}

func ListPins(ctx context.Context, db *sql.DB, server string) ([]Pin, error) {
	rows, err := db.QueryContext(ctx, `SELECT server, tool, status, definition_hash, definition_json, COALESCE(accepted_hash, ''),
		accepted_json, accepted_at, COALESCE(accepted_by, ''), changed_at FROM mcp_tools
		WHERE ? = '' OR server = ? ORDER BY server, tool`, server, server)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Pin{}
	for rows.Next() {
		var p Pin
		var def string
		var accepted sql.NullString
		var acceptedAt sql.NullInt64
		var changed int64
		if err := rows.Scan(&p.Server, &p.Tool, &p.Status, &p.Hash, &def, &p.AcceptedHash, &accepted, &acceptedAt, &p.AcceptedBy, &changed); err != nil {
			return nil, err
		}
		p.Definition = json.RawMessage(def)
		if accepted.Valid {
			p.Accepted = json.RawMessage(accepted.String)
		}
		if acceptedAt.Valid {
			t := time.UnixMilli(acceptedAt.Int64)
			p.AcceptedAt = &t
		}
		p.ChangedAt = time.UnixMilli(changed)
		p.Description = visibleDescription(p.Definition)
		p.AcceptedDescription = visibleDescription(p.Accepted)
		p.Refused = refusal(p.Definition)
		out = append(out, p)
	}
	return out, rows.Err()
}

func visibleDescription(raw json.RawMessage) string {
	var d Definition
	if len(raw) == 0 || json.Unmarshal(raw, &d) != nil {
		return ""
	}
	return Visible(d.Description)
}

func Instructions(ctx context.Context, db *sql.DB, server string) (string, error) {
	var s string
	err := db.QueryRowContext(ctx, `SELECT instructions FROM mcp_servers WHERE server = ?`, server).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return s, err
}

// Accept records that the owner reviewed exactly the definition with this hash.
func Accept(ctx context.Context, db *sql.DB, now time.Time, server, tool, hash, by string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op once the transaction commits
	var def string
	err = tx.QueryRowContext(ctx, `SELECT definition_json FROM mcp_tools
		WHERE server = ? AND tool = ? AND definition_hash = ? AND status != 'removed'`, server, tool, hash).Scan(&def)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s__%s: %w", server, tool, ErrHashMismatch)
	}
	if err != nil {
		return fmt.Errorf("read %s__%s: %w", server, tool, err)
	}
	if why := refusal(json.RawMessage(def)); why != "" {
		return fmt.Errorf("%s__%s: %w: %s", server, tool, ErrHiddenCharacters, why)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_tools SET status = 'accepted', accepted_hash = definition_hash,
		accepted_json = definition_json, accepted_at = ?, accepted_by = ?
		WHERE server = ? AND tool = ? AND definition_hash = ?`,
		now.UnixMilli(), by, server, tool, hash); err != nil {
		return err
	}
	if err := logs.Record(ctx, tx, now, "", by, "mcp.tool_accepted", server+"__"+tool,
		map[string]string{"server": server, "tool": tool, "hash": hash}); err != nil {
		return err
	}
	return tx.Commit()
}

func notifyNotification(assignmentID, key, title, body string) notify.Notification {
	return notify.Notification{AssignmentID: assignmentID, DedupKey: key, Severity: assignments.SeverityAction, Title: title, Body: body}
}
