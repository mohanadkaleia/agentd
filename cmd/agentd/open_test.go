package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentd/internal/state/system"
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
	if !strings.Contains(out.String(), "Opened the sign-in page for http://"+l.Listen) || !strings.Contains(out.String(), "paste the API token") {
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

func TestBrowserCommand(t *testing.T) {
	url := "http://127.0.0.1:7777/#login=" + openCode
	noCodeInArgs := func(t *testing.T, args []string) {
		t.Helper()
		for _, a := range args {
			if strings.Contains(a, "login=") {
				t.Errorf("argument %q carries the login code", a)
			}
		}
	}
	t.Run("darwin", func(t *testing.T) {
		cmd, err := browserCommand("darwin", url)
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Path != "/usr/bin/osascript" || !slices.Equal(cmd.Args, []string{"/usr/bin/osascript", "-"}) {
			t.Fatalf("command %s %v", cmd.Path, cmd.Args)
		}
		script, err := io.ReadAll(cmd.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		if want := `open location "` + url + `"`; string(script) != want {
			t.Errorf("script %q, want %q", script, want)
		}
		noCodeInArgs(t, cmd.Args)
	})
	t.Run("darwin refuses a quote", func(t *testing.T) {
		bad := url + `" & do shell script "id`
		_, err := browserCommand("darwin", bad)
		if err == nil || strings.Contains(err.Error(), bad) || strings.Contains(err.Error(), openCode) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("linux", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		cmd, err := browserCommand("linux", url)
		if err != nil {
			t.Fatal(err)
		}
		if len(cmd.Args) != 2 || cmd.Args[0] != "xdg-open" || !strings.HasPrefix(cmd.Args[1], tmp+string(filepath.Separator)) {
			t.Fatalf("args %v", cmd.Args)
		}
		body, err := os.ReadFile(cmd.Args[1])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), url) {
			t.Errorf("redirect file lacks the URL:\n%s", body)
		}
		noCodeInArgs(t, cmd.Args)
	})
	t.Run("windows", func(t *testing.T) {
		if _, err := browserCommand("windows", url); err == nil {
			t.Fatal("want an error")
		}
	})
}

func TestRedirectFileIsPrivate(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	url := "http://127.0.0.1:7777/#login=" + openCode
	path, err := redirectFile(url)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(path, openCode) {
		t.Fatalf("path %s contains the login code", path)
	}
	for p, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", p, got, want)
		}
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`content="0;url=` + url + `"`, `href="` + url + `"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("redirect file lacks %s:\n%s", want, body)
		}
	}
}

func TestRedirectFileEscapes(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	path, err := redirectFile(`http://x/"><script>`)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "<script>") || !strings.Contains(string(body), "&#34;&gt;&lt;script&gt;") {
		t.Fatalf("URL not escaped:\n%s", body)
	}
}

func TestRedirectFileRemovesStaleOnes(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	old, recent := filepath.Join(tmp, "agentd-open-old"), filepath.Join(tmp, "agentd-open-new")
	for _, d := range []string{old, recent} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	if _, err := redirectFile("http://x/"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("stale %s still there (err %v)", old, err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Errorf("recent %s removed: %v", recent, err)
	}
}

func TestRunOpener(t *testing.T) {
	if err := runOpener(exec.Command("true"), time.Second); err != nil {
		t.Errorf("true: %v", err)
	}
	if err := runOpener(exec.Command("false"), time.Second); err == nil {
		t.Error("false: want an error")
	}
	t.Cleanup(func() { time.Sleep(time.Second) }) // let the sleep child exit and be reaped
	start := time.Now()
	if err := runOpener(exec.Command("sleep", "1"), 50*time.Millisecond); err != nil {
		t.Errorf("sleep: %v", err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("runOpener waited %v for a long-running opener", d)
	}
}

func TestRunOpenerHidesTokens(t *testing.T) {
	token := strings.Repeat("a", 32)
	t.Setenv("AGENTD_API_TOKEN", token)
	t.Setenv("ANTHROPIC_API_KEY", "k")
	var out bytes.Buffer
	cmd := exec.Command("env")
	cmd.Stdout = &out
	if err := runOpener(cmd, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	env := out.String()
	if strings.Contains(env, token) || strings.Contains(env, "ANTHROPIC_API_KEY=") {
		t.Errorf("the opener sees a token:\n%s", env)
	}
	if !strings.Contains(env, "PATH=") {
		t.Errorf("the opener lost PATH:\n%s", env)
	}
}

func TestOpenerEnv(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{nil, []string{}},
		{
			[]string{"PATH=/bin", "AGENTD_API_TOKEN=x", "AGENTD_DB=y", "ANTHROPIC_API_KEY=k", "DISPLAY=:0", "XAGENTD=z"},
			[]string{"PATH=/bin", "DISPLAY=:0", "XAGENTD=z"},
		},
	}
	for _, tc := range cases {
		if got := openerEnv(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("openerEnv(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestRunOpenerOwnProcessGroup(t *testing.T) {
	var out bytes.Buffer
	cmd := exec.Command("sh", "-c", "ps -o pgid= -p $$")
	cmd.Stdout = &out
	if err := runOpener(cmd, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(out.String())
	if got == "" || got == strconv.Itoa(syscall.Getpgrp()) {
		t.Fatalf("opener process group %q, agentd's is %d", got, syscall.Getpgrp())
	}
}
