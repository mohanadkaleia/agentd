package anthropic

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"

	"agentd/internal/llm"
)

// unsetenv clears k for the test; t.Setenv restores it afterwards.
func unsetenv(t *testing.T, k string) {
	t.Setenv(k, "")
	if err := os.Unsetenv(k); err != nil {
		t.Fatal(err)
	}
}

func apiError(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After-Ms", "1")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"type":"error","error":{"type":"some_error","message":"status %d"}}`, status)
	}
}

// hijack hands the raw connection to write, then closes it.
func hijack(t *testing.T, write string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString(write) // the client under test sees whatever arrives before the close
		_ = buf.Flush()
	}
}

// unreachable fails the test if a request reaches the server.
func unreachable(t *testing.T) http.HandlerFunc {
	return func(http.ResponseWriter, *http.Request) {
		t.Errorf("a request without credentials was sent")
	}
}

// readThenDrop reads the whole request, then closes the connection without answering.
func readThenDrop(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the request must be fully written before the drop
		hijack(t, "")(w, r)
	}
}

// countingTransport counts the requests a caller-supplied HTTP client sends.
type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(req)
}

func TestFailedCallIsNotBilledOnlyWhenItProvablyCostNothing(t *testing.T) {
	cut := "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"id\":"
	brokenStream := "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n" +
		fmt.Sprintf("%x\r\n%s\r\n", len("event: message_start\ndata: "+sameTurnEvents[0]+"\n\n"),
			"event: message_start\ndata: "+sameTurnEvents[0]+"\n\n")
	cases := []struct {
		name      string
		handler   http.HandlerFunc
		noKey     bool
		refused   bool // the server is closed before the call, so the connection is refused
		ownClient bool // the caller supplies its own HTTP client
		stream    bool
		retries   int
		timeout   time.Duration
		notBilled bool
		unsent    bool // the adapter refuses the call before sending it
	}{
		{name: "no credentials", handler: unreachable(t), noKey: true, notBilled: true, unsent: true},
		{name: "no credentials, streamed", handler: unreachable(t), noKey: true, stream: true, notBilled: true, unsent: true},
		{name: "connection refused", refused: true, notBilled: true},
		{name: "connection refused, streamed", refused: true, stream: true, notBilled: true},
		{name: "400", handler: apiError(400), notBilled: true},
		{name: "401", handler: apiError(401), notBilled: true},
		{name: "401, streamed", handler: apiError(401), stream: true, notBilled: true},
		{name: "403", handler: apiError(403), notBilled: true},
		{name: "404", handler: apiError(404), notBilled: true},
		{name: "429 on every retry", handler: apiError(429), retries: 2, notBilled: true},
		{name: "500", handler: apiError(500)},
		{name: "529", handler: apiError(529)},
		{name: "529 then 400", handler: func() http.HandlerFunc {
			var n atomic.Int32
			return func(w http.ResponseWriter, r *http.Request) {
				if n.Add(1) == 1 {
					apiError(529)(w, r)
					return
				}
				apiError(400)(w, r)
			}
		}(), retries: 1},
		{name: "connection dropped with no response", handler: hijack(t, "")},
		{name: "connection dropped after the request is written", handler: readThenDrop(t)},
		{name: "own client, 400", handler: apiError(400), ownClient: true, notBilled: true},
		{name: "own client, 500", handler: apiError(500), ownClient: true},
		{name: "own client, 200 cut short", handler: hijack(t, cut), ownClient: true},
		{name: "connection closed after headers", handler: hijack(t, cut)},
		{name: "timeout mid-request", timeout: 50 * time.Millisecond, handler: func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // once the body is read, the server notices the client leaving
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}},
		{name: "200 stream broken midway", handler: hijack(t, brokenStream), stream: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE",
				"ANTHROPIC_FEDERATION_RULE_ID", "ANTHROPIC_ORGANIZATION_ID", "ANTHROPIC_IDENTITY_TOKEN_FILE",
				"ANTHROPIC_IDENTITY_TOKEN", "ANTHROPIC_BASE_URL"} {
				unsetenv(t, k)
			}
			t.Setenv("ANTHROPIC_CONFIG_DIR", t.TempDir())
			var sent atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent.Add(1)
				tc.handler(w, r)
			}))
			defer srv.Close()
			opts := []option.RequestOption{option.WithBaseURL(srv.URL), option.WithMaxRetries(tc.retries)}
			if !tc.noKey {
				opts = append(opts, option.WithAPIKey("test"))
			}
			client := &countingTransport{}
			if tc.ownClient {
				opts = append(opts, option.WithHTTPClient(&http.Client{Transport: client}))
			}
			if tc.refused {
				srv.Close()
			}
			p := New(Config{Options: opts})
			ctx := context.Background()
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}
			req := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}
			var err error
			if tc.stream {
				_, err = p.Stream(ctx, req, func(llm.Delta) {})
			} else {
				_, err = p.Complete(ctx, req)
			}
			if err == nil {
				t.Fatal("want an error")
			}
			if got := errors.Is(err, llm.ErrNotBilled); got != tc.notBilled {
				t.Fatalf("not billed = %v, want %v (err: %v)", got, tc.notBilled, err)
			}
			if !strings.HasPrefix(err.Error(), "anthropic: ") {
				t.Fatalf("error text = %q, want the adapter's own", err)
			}
			if tc.notBilled && errors.Unwrap(err).Error() != err.Error() {
				t.Fatalf("marking the error changed its text: %q vs %q", err, errors.Unwrap(err))
			}
			want := int32(tc.retries + 1)
			if tc.unsent {
				want = 0
				if !strings.Contains(err.Error(), "no API key or auth token") {
					t.Fatalf("err = %q, want it to name the missing credentials", err)
				}
			}
			if tc.handler != nil && tc.timeout == 0 && sent.Load() != want {
				t.Fatalf("requests sent = %d, want %d", sent.Load(), want)
			}
			if tc.ownClient && client.n.Load() != want {
				t.Fatalf("requests through the caller's client = %d, want %d", client.n.Load(), want)
			}
		})
	}
}

func TestCallCancelledBeforeSendingIsNotBilled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a request was sent after its context ended")
	}))
	defer srv.Close()
	p := New(Config{Options: []option.RequestOption{option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.Complete(ctx, llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if !errors.Is(err, llm.ErrNotBilled) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want a cancelled call marked not billed", err)
	}
}

func TestRequestWithOtherCredentialsIsSent(t *testing.T) {
	cases := []struct {
		name string
		env  bool
		opt  option.RequestOption
	}{
		{name: "auth token option", opt: option.WithAuthToken("t")},
		{name: "auth token in the environment", env: true},
		{name: "outer credential middleware", opt: option.WithMiddleware(
			func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
				req.Header.Set("Authorization", "Bearer t")
				return next(req)
			})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE",
				"ANTHROPIC_FEDERATION_RULE_ID", "ANTHROPIC_ORGANIZATION_ID", "ANTHROPIC_IDENTITY_TOKEN_FILE",
				"ANTHROPIC_IDENTITY_TOKEN", "ANTHROPIC_BASE_URL"} {
				unsetenv(t, k)
			}
			t.Setenv("ANTHROPIC_CONFIG_DIR", t.TempDir())
			if tc.env {
				t.Setenv("ANTHROPIC_AUTH_TOKEN", "t")
			}
			var sent atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent.Add(1)
				if r.Header.Get("Authorization") != "Bearer t" {
					t.Errorf("Authorization = %q, want the configured token", r.Header.Get("Authorization"))
				}
				apiError(401)(w, r)
			}))
			defer srv.Close()
			opts := []option.RequestOption{option.WithBaseURL(srv.URL), option.WithMaxRetries(0)}
			if tc.opt != nil {
				opts = append(opts, tc.opt)
			}
			_, err := New(Config{Options: opts}).Complete(context.Background(),
				llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
			if err == nil {
				t.Fatal("want an error")
			}
			if sent.Load() != 1 {
				t.Fatalf("requests sent = %d, want 1 (err: %v)", sent.Load(), err)
			}
		})
	}
}
