package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"

	"agentd/internal/state/system"
)

var loginCodePattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// openCommand opens the web app in the browser, signed in with a single-use login code.
// launch opens a URL in the browser; nil means there is no browser to open it in.
func openCommand(ctx context.Context, db *sql.DB, out io.Writer, launch func(string) error) error {
	l, alive, err := system.Alive(ctx, db, time.Now())
	if err != nil {
		return err
	}
	if !alive {
		return &exitError{code: exitNotRunning, msg: notRunningHint}
	}
	if l.Listen == "" {
		return fmt.Errorf("the running agentd serves no web app. Start it with `agentd serve -listen 127.0.0.1:7777`, " +
			"or run `agentd restart` if the installed service sets -listen")
	}
	token := apiToken(l)
	if token == "" {
		if l.TokenFile == "" {
			return fmt.Errorf("no API token: set AGENTD_API_TOKEN to the token agentd serve uses")
		}
		return fmt.Errorf("cannot read the API token from %s", l.TokenFile)
	}
	code, err := mintLoginCode(ctx, l, token)
	if err != nil {
		return err
	}
	base := "http://" + l.Listen
	url := base + "/#login=" + code
	if launch != nil {
		if err := launch(url); err == nil {
			fmt.Fprintf(out, "Opened the sign-in page for %s (it works once, for 1 minute). If your browser did not show it, open %s and paste the API token.\n", base, base)
			return nil
		}
	}
	fmt.Fprintf(out, "Could not open a browser; open this within a minute (it works once):\n%s\n", url)
	return nil
}

func mintLoginCode(ctx context.Context, l system.Liveness, token string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+l.Listen+"/api/ui/login-code", nil)
	if err != nil {
		return "", fmt.Errorf("login code: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		return "", fmt.Errorf("ask agentd at %s for a login code: %w", l.Listen, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		where := "AGENTD_API_TOKEN"
		if os.Getenv("AGENTD_API_TOKEN") == "" {
			where = l.TokenFile
		}
		return "", fmt.Errorf("agentd refused the API token from %s; it may have changed since agentd started (`agentd restart`)", where)
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&body); err != nil || res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ask agentd for a login code: status %d", res.StatusCode)
	}
	if !loginCodePattern.MatchString(body.Code) {
		return "", fmt.Errorf("agentd returned a malformed login code")
	}
	return body.Code, nil
}

// apiToken is the token for the running server's API: AGENTD_API_TOKEN, else its token file.
func apiToken(l system.Liveness) string {
	if token := os.Getenv("AGENTD_API_TOKEN"); token != "" {
		return token
	}
	if l.TokenFile == "" {
		return ""
	}
	body, err := os.ReadFile(l.TokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

// launchBrowser opens a URL in the default browser of this system, or is nil when it has none.
func launchBrowser() func(string) error {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil
	}
	return func(url string) error {
		cmd, err := browserCommand(runtime.GOOS, url)
		if err != nil {
			return err
		}
		return runOpener(cmd, 3*time.Second)
	}
}

// browserCommand is the command that opens url in the default browser on goos. The URL carries a
// one-time login code, so it never goes on a command line, where any local user could read it with
// ps: on macOS osascript reads `open location` (the default http handler) from stdin; on Linux
// xdg-open opens a private redirect file.
func browserCommand(goos, url string) (*exec.Cmd, error) {
	switch goos {
	case "darwin":
		if strings.ContainsAny(url, `"\`) || strings.ContainsFunc(url, unicode.IsControl) {
			return nil, fmt.Errorf("the web app address cannot be passed to the browser") // never echo url: it holds the code
		}
		cmd := exec.CommandContext(context.Background(), "/usr/bin/osascript", "-")
		cmd.Stdin = strings.NewReader(`open location "` + url + `"`)
		return cmd, nil
	case "linux":
		path, err := redirectFile(url)
		if err != nil {
			return nil, err
		}
		return exec.CommandContext(context.Background(), "xdg-open", path), nil //nolint:gosec // G204: fixed opener, a file path as its one argument, no shell
	}
	return nil, fmt.Errorf("no browser opener on %s", goos)
}

// redirectFile writes an owner-only HTML file that redirects to url and returns its path. It is
// used on Linux, to keep the one-time login code out of argv, where any local user could read it
// with ps. Known limit: xdg-open opens it with the default app for HTML files, normally the
// browser, and a sandboxed (snap/flatpak) browser cannot read the host's temporary directory; the
// owner then runs `agentd open` again or pastes the token.
func redirectFile(url string) (string, error) {
	stale, _ := filepath.Glob(filepath.Join(os.TempDir(), "agentd-open-*")) // the pattern is fixed and valid
	for _, old := range stale {
		if info, err := os.Stat(old); err == nil && time.Since(info.ModTime()) > 2*time.Minute {
			_ = os.RemoveAll(old) // best-effort cleanup of earlier runs; a leftover only holds a used code
		}
	}
	dir, err := os.MkdirTemp("", "agentd-open-")
	if err != nil {
		return "", fmt.Errorf("sign-in file: %w", err)
	}
	esc := html.EscapeString(url)
	body := fmt.Sprintf(`<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=%s"><title>agentd</title><a href="%s">Open agentd</a>`, esc, esc)
	path := filepath.Join(dir, "open.html")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return "", fmt.Errorf("sign-in file: %w", err)
	}
	return path, nil
}

// openerEnv is environ without agentd's own settings and the model API key, so the browser and
// anything it starts never see a token. It is not an allowlist because xdg-open and browsers need
// the desktop session's variables (DISPLAY, WAYLAND_DISPLAY, DBUS_SESSION_BUS_ADDRESS, XDG_*).
func openerEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		if strings.HasPrefix(kv, "AGENTD_") || strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// runOpener starts cmd and waits up to wait for it to finish. An opener still running after that
// is the browser itself in the foreground (xdg-open can exec it), so it is left running and counts
// as success; a failure after that point goes unreported. It runs in its own process group, so
// Ctrl-C on agentd does not reach it, and without agentd's tokens in its environment.
func runOpener(cmd *exec.Cmd, wait time.Duration) error {
	cmd.Env = openerEnv(os.Environ())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	name := filepath.Base(cmd.Path)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	case <-time.After(wait):
		return nil
	}
}
