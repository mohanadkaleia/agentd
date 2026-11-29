package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agentd/internal/system"
)

const (
	openToken = "open-test-token-0123456789abcdef"
	openCode  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// openWorld records a running server whose API is srv and whose token is in a 0600 file.
func openWorld(t *testing.T, handler http.HandlerFunc, listen bool) (*chatWorld, system.Liveness) {
	t.Setenv("AGENTD_API_TOKEN", "")
	w := newChatWorld(t, false)
	tokenFile := filepath.Join(t.TempDir(), "api-token")
	if err := os.WriteFile(tokenFile, []byte(openToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := system.Liveness{PID: os.Getpid(), At: time.Now(), TokenFile: tokenFile}
	if listen {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		l.Listen = strings.TrimPrefix(srv.URL, "http://")
	}
	if err := system.Beat(w.ctx, w.db, l); err != nil {
		t.Fatal(err)
	}
	return w, l
}

func mintHandler(t *testing.T) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/ui/login-code" || r.Header.Get("Authorization") != "Bearer "+openToken {
			t.Errorf("request %s %s with %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
			http.Error(rw, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		_, _ = rw.Write([]byte(`{"code":"` + openCode + `"}`)) // a failed write fails the test's decode
	}
}

func TestOpenLaunchesASignedInURL(t *testing.T) {
	w, l := openWorld(t, mintHandler(t), true)
	var opened string
	var out bytes.Buffer
	if err := openCommand(w.ctx, w.db, &out, func(url string) error { opened = url; return nil }); err != nil {
		t.Fatal(err)
	}
	if want := "http://" + l.Listen + "/#login=" + openCode; opened != want {
		t.Fatalf("opened %q, want %q", opened, want)
	}
	if !strings.Contains(out.String(), "Opened http://"+l.Listen) {
		t.Fatalf("output: %q", out.String())
	}
	for _, secret := range []string{openToken, openCode} {
		if strings.Contains(out.String(), secret) {
			t.Fatalf("output shows a secret: %q", out.String())
		}
	}
}

func TestOpenPrintsTheURLWhenNoBrowserOpens(t *testing.T) {
	for name, launch := range map[string]func(string) error{
		"launch fails": func(string) error { return errors.New("no display") },
		"no browser":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			w, l := openWorld(t, mintHandler(t), true)
			var out bytes.Buffer
			if err := openCommand(w.ctx, w.db, &out, launch); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "http://"+l.Listen+"/#login="+openCode) || !strings.Contains(out.String(), "within a minute") {
				t.Fatalf("output: %q", out.String())
			}
		})
	}
}

func TestOpenExplainsWhyItCannot(t *testing.T) {
	launch := func(string) error {
		t.Error("a browser was opened")
		return nil
	}
	t.Run("not running", func(t *testing.T) {
		t.Setenv("AGENTD_API_TOKEN", "")
		w := newChatWorld(t, false)
		err := openCommand(w.ctx, w.db, &bytes.Buffer{}, launch)
		if code(err) != exitNotRunning || !strings.Contains(err.Error(), notRunningHint) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no listen address", func(t *testing.T) {
		w, _ := openWorld(t, nil, false)
		err := openCommand(w.ctx, w.db, &bytes.Buffer{}, launch)
		if err == nil || !strings.Contains(err.Error(), "-listen 127.0.0.1:7777") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("token refused", func(t *testing.T) {
		w, l := openWorld(t, func(rw http.ResponseWriter, _ *http.Request) {
			http.Error(rw, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		}, true)
		err := openCommand(w.ctx, w.db, &bytes.Buffer{}, launch)
		if err == nil || !strings.Contains(err.Error(), l.TokenFile) || strings.Contains(err.Error(), openToken) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("token file unreadable", func(t *testing.T) {
		w, l := openWorld(t, mintHandler(t), true)
		if err := os.Remove(l.TokenFile); err != nil {
			t.Fatal(err)
		}
		err := openCommand(w.ctx, w.db, &bytes.Buffer{}, launch)
		if err == nil || !strings.Contains(err.Error(), l.TokenFile) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestBrowserCommandPerOS(t *testing.T) {
	cases := []struct {
		goos string
		want []string
	}{
		{"darwin", []string{"/usr/bin/open"}},
		{"linux", []string{"xdg-open"}},
		{"windows", nil},
		{"plan9", nil},
	}
	for _, tc := range cases {
		if got := browser(tc.goos); !slices.Equal(got, tc.want) {
			t.Errorf("browser(%q) = %v, want %v", tc.goos, got, tc.want)
		}
	}
}
