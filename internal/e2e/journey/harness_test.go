// Package journey_test drives a whole agentd the way the owner does: a fresh database, the
// runner serving in the background on the real clock, and the HTTP API the web UI calls.
package journey_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentd/internal/api"
	"agentd/internal/app"
	"agentd/internal/chat"
	"agentd/internal/chat/chattest"
	"agentd/internal/llm"
	"agentd/internal/notify"
	"agentd/internal/testutil"
	"agentd/internal/tools"
)

const token = "journey-token"

const callEstimate = 2_000_000 // $2 of the chat's $5 budget: three held calls would use it up

// model wraps the scripted agent with a key that can be made bad, and estimates each
// call's cost so each call reserves budget like a real provider.
type model struct {
	*chattest.Agent
	mu  sync.Mutex
	err error
}

func (m *model) MaxCostMicros(llm.Request) int64 { return callEstimate }

func (m *model) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	m.mu.Lock()
	err := m.err
	m.mu.Unlock()
	if err != nil {
		return llm.Response{}, err
	}
	return m.Agent.Complete(ctx, req)
}

// fail makes every call return err; nil fixes the key.
func (m *model) fail(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

// clock is the real time plus an offset that skip moves forward, so schedules and
// leases see days pass while the runner keeps polling on real time.
type clock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *clock) skip(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

// phone records the notifications delivered to the owner's phone.
type phone struct {
	mu  sync.Mutex
	got []notify.Message
}

func (p *phone) Send(_ context.Context, m notify.Message) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, m)
	return fmt.Sprintf("push-%d", len(p.got)), nil
}

func (p *phone) delivered() []notify.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]notify.Message(nil), p.got...)
}

type journey struct {
	t     *testing.T
	app   *app.App
	model *model
	clock *clock
	phone *phone
	srv   *httptest.Server
	conv  string
}

// start runs agentd on a new database as `agentd serve` does, with turn answering the
// owner's chat messages.
func start(t *testing.T, turn func(owner string, req llm.Request) llm.Message, work func(llm.Request) llm.Message) *journey {
	t.Helper()
	db := testutil.Open(t, testutil.DBPath(t))
	mailbox, err := tools.NewMailbox(t.Context(), db, 0)
	if err != nil {
		t.Fatal(err)
	}
	m := &model{Agent: &chattest.Agent{Turn: turn, Work: work}}
	c := &clock{}
	a := app.New(db, m, "cloud", tools.NewRegistry(mailbox), c.now)
	a.Runner.BaseBackoff = 20 * time.Millisecond
	p := &phone{}
	a.Deliverer.Channel = p
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := a.Chat.ChatAssignment(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	served := make(chan struct{})
	go func() {
		defer close(served)
		a.Runner.Serve(ctx, "journey", 3, 20*time.Millisecond, log)
	}()
	srv := httptest.NewServer((&api.Server{App: a, Token: token, Log: log}).Handler())
	// Registered after testutil.Open's cleanup, so it runs first: serving stops before the
	// database closes. Both stop before the test ends, so their logs may go to t.Output().
	t.Cleanup(func() {
		cancel()
		<-served
		srv.Close()
	})
	j := &journey{t: t, app: a, model: m, clock: c, phone: p, srv: srv}
	var convs []struct {
		ID string `json:"id"`
	}
	j.do(http.MethodGet, "/api/conversations", nil, &convs)
	if len(convs) == 0 {
		t.Fatal("GET /api/conversations returned no conversation")
	}
	j.conv = convs[0].ID
	return j
}

// do calls the API as the owner and decodes the reply into out, when given.
func (j *journey) do(method, path string, body, out any) {
	j.t.Helper()
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			j.t.Fatal(err)
		}
		in = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(j.t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, j.srv.URL+path, in)
	if err != nil {
		j.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := j.srv.Client().Do(req)
	if err != nil {
		j.t.Fatalf("%s %s: %v\n%s", method, path, err, j.dump())
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		j.t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		j.t.Fatalf("%s %s: status %d: %s", method, path, resp.StatusCode, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			j.t.Fatalf("%s %s: decode %s: %v", method, path, raw, err)
		}
	}
}

// say sends an owner message from the web UI.
func (j *journey) say(text string) chat.Message {
	j.t.Helper()
	var out struct {
		Message chat.Message `json:"message"`
	}
	j.do(http.MethodPost, "/api/conversations/"+j.conv+"/messages", map[string]string{"text": text}, &out)
	if out.Message.TurnTaskID == "" {
		j.t.Fatalf("POST message %q: no turn_task_id in reply", text)
	}
	return out.Message
}

func (j *journey) thread() []chat.Message {
	j.t.Helper()
	var msgs []chat.Message
	j.do(http.MethodGet, "/api/conversations/"+j.conv+"/messages", nil, &msgs)
	return msgs
}

// await polls the thread until a message matches, as the web UI would show it.
func (j *journey) await(what string, match func(chat.Message) bool) chat.Message {
	j.t.Helper()
	var found chat.Message
	j.until(what, func() bool {
		for _, m := range j.thread() {
			if match(m) {
				found = m
				return true
			}
		}
		return false
	})
	return found
}

// until polls done until it holds, failing with the dump after 10s.
func (j *journey) until(what string, done func() bool) {
	j.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			j.t.Fatalf("%s: not seen within 10s\n%s", what, j.dump())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// skip moves agentd's clock forward, as if d passed.
func (j *journey) skip(d time.Duration) {
	j.t.Helper()
	j.until("no task running", func() bool {
		return j.count(`SELECT COUNT(*) FROM tasks WHERE status = 'running'`) == 0
	})
	j.clock.skip(d)
}

// decide approves or rejects a card from the thread, as its buttons do.
func (j *journey) decide(card chat.Message, approve bool) {
	j.t.Helper()
	verb := "reject"
	if approve {
		verb = "approve"
	}
	j.do(http.MethodPost, "/api/approvals/"+card.RefID+"/"+verb, nil, nil)
}

// count runs a counting query on the database.
func (j *journey) count(query string, args ...any) int {
	j.t.Helper()
	var n int
	if err := j.app.DB.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		j.t.Fatal(err)
	}
	return n
}

// replyTo matches the agent's reply on the turn that sent started.
func replyTo(sent chat.Message) func(chat.Message) bool {
	return func(m chat.Message) bool { return m.Author == chat.Agent && m.TurnTaskID == sent.TurnTaskID }
}

// dump reads what a stuck journey needs explained straight from the database.
func (j *journey) dump() string {
	var b strings.Builder
	section := func(title, query string, cols int) {
		fmt.Fprintf(&b, "%s:\n", title)
		rows, err := j.app.DB.QueryContext(context.Background(), query)
		if err != nil {
			fmt.Fprintf(&b, "  query: %v\n", err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			vals := make([]sql.NullString, cols)
			ptrs := make([]any, cols)
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				fmt.Fprintf(&b, "  scan: %v\n", err)
				return
			}
			fields := make([]string, cols)
			for i, v := range vals {
				fields[i] = v.String
				if !v.Valid {
					fields[i] = "NULL"
				}
			}
			fmt.Fprintf(&b, "  %s\n", strings.Join(fields, " | "))
		}
		if err := rows.Err(); err != nil {
			fmt.Fprintf(&b, "  rows: %v\n", err)
		}
	}
	section("tasks (id | title | status | attempts | next_run_at | lease_owner | lease_until | result)",
		`SELECT id, title, status, attempt_count || '/' || max_attempts, next_run_at, lease_owner, lease_until, result_json
		FROM tasks ORDER BY created_at, rowid`, 8)
	section("model reservations (status | count | estimate micros)",
		`SELECT status, COUNT(*), SUM(estimate_micros) FROM model_reservations GROUP BY status ORDER BY status`, 3)
	section("assignments not active (id | name | status | paused_by | status_reason)",
		`SELECT id, name, status, paused_by, status_reason FROM assignments WHERE status != 'active' ORDER BY id`, 5)
	section("halted", `SELECT value FROM system_state WHERE key = 'halted'`, 1)
	section("pending approvals (id | tool | task)",
		`SELECT ap.id, ac.tool_name, ac.task_id FROM approvals ap JOIN actions ac ON ac.id = ap.action_id
		WHERE ap.status = 'pending' ORDER BY ap.requested_at`, 3)
	msgs, err := j.app.Chat.Messages(context.Background(), j.conv, 0, 500)
	b.WriteString("last messages (author | kind | turn | text):\n")
	if err != nil {
		fmt.Fprintf(&b, "  read: %v\n", err)
	}
	for _, m := range msgs[max(len(msgs)-5, 0):] {
		fmt.Fprintf(&b, "  %s | %s | %s | %s\n", m.Author, m.Kind, m.TurnTaskID, m.Text())
	}
	return b.String()
}
