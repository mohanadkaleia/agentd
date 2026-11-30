package ntfy_test

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentd/internal/assignments"
	"agentd/internal/notify"
	"agentd/internal/notify/ntfy"
	"agentd/internal/tools"
)

type received struct {
	title, priority, body string
}

func server(t *testing.T, status int) (*ntfy.Channel, *[]received) {
	var got []received
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		title, _ := new(mime.WordDecoder).DecodeHeader(r.Header.Get("Title"))
		got = append(got, received{title, r.Header.Get("Priority"), string(body)})
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"id":"msg-1"}`) // a failed write only means the client went away
	}))
	t.Cleanup(srv.Close)
	return &ntfy.Channel{HTTP: srv.Client(), TopicURL: srv.URL + "/agentd-secret-topic"}, &got
}

var alert = notify.Message{ID: "ntf_1", Assignment: "Portfolio", Severity: assignments.SeverityAction,
	Title: "استرداد: Refund approved\r\nX-Injected: 1", Body: "Account 1234 balance is $5,000"}

func TestDefaultPushRevealsNothingButThatAttentionIsNeeded(t *testing.T) {
	ch, got := server(t, 200)
	ref, err := ch.Send(context.Background(), alert)
	if err != nil || ref != "msg-1" {
		t.Fatalf("send = %q, %v", ref, err)
	}
	r := (*got)[0]
	if strings.Contains(r.body+r.title, "1234") || strings.Contains(r.title, "Refund") {
		t.Fatalf("private push leaked content: %+v", r)
	}
	if !strings.Contains(r.body, "Portfolio needs your attention") || r.priority != "high" {
		t.Fatalf("push = %+v", r)
	}
}

func TestFullContentIsHeaderSafe(t *testing.T) {
	ch, got := server(t, 200)
	ch.FullContent = true
	if _, err := ch.Send(context.Background(), alert); err != nil {
		t.Fatal(err)
	}
	r := (*got)[0]
	if r.title != "استرداد: Refund approved X-Injected: 1" || r.body != alert.Body {
		t.Fatalf("push = %+v", r)
	}
}

func TestErrorsAreClassifiedAndNeverShowTheTopic(t *testing.T) {
	for status, permanent := range map[int]bool{503: false, 429: false, 403: true, 400: true} {
		ch, _ := server(t, status)
		_, err := ch.Send(context.Background(), alert)
		if err == nil || errors.Is(err, notify.ErrPermanent) != permanent {
			t.Fatalf("%d: err = %v, want permanent=%v", status, err, permanent)
		}
	}
	ch := &ntfy.Channel{HTTP: http.DefaultClient, TopicURL: "http://127.0.0.1:1/agentd-secret-topic"}
	_, err := ch.Send(context.Background(), alert)
	if err == nil || strings.Contains(err.Error(), "secret-topic") || errors.Is(err, notify.ErrPermanent) {
		t.Fatalf("unreachable server err = %v, want a transient error without the topic", err)
	}
}

func TestFullContentTitleCarriesNoLineBreakerOrBidi(t *testing.T) {
	ch, got := server(t, 200)
	ch.FullContent = true
	m := alert
	m.Title = "Refund\u2028approved \u202eby\u0085you"
	if _, err := ch.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r := (*got)[0]
	if strings.ContainsAny(r.title, "\u2028\u202e\u0085") || r.title != "Refund approved by you" {
		t.Fatalf("title = %q, want it flat", r.title)
	}
}

// A title in ASCII is sent as written, so a model could write an RFC 2047 encoded-word itself:
// the server must not decode it into a line break or an escape.
func TestFullContentTitleCannotCarryItsOwnEncodedWord(t *testing.T) {
	for _, title := range []string{
		"=?UTF-8?B?V2Vla2x5IHJlcG9ydCByZWFkeQphZ2VudGQ6IGFjdGlvbiBuZWVkZWQbWzMxbQ==?=",
		"=?UTF-8?Q?ok=0Aagentd:_action_needed=1B[2J?=",
		"\u0627\u0633\u062a\u0631\u062f\u0627\u062f =?UTF-8?Q?a=0Ab?=",
	} {
		ch, got := server(t, 200)
		ch.FullContent = true
		m := alert
		m.Title = title
		if _, err := ch.Send(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		if r := (*got)[0]; tools.BreaksLine(r.title) {
			t.Errorf("title %q arrived as %q, want no line break or escape", title, r.title)
		}
	}
}
