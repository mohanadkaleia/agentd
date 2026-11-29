package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"regexp"
	"strings"
	"testing"

	"agentd/internal/testutil/airline"
)

func browser(t *testing.T, e *env) (*http.Client, string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	res, err := c.Post(e.srv.URL+"/ui/session", "application/json", strings.NewReader(`{"token":"`+token+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct{ CSRF string }
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || body.CSRF == "" {
		t.Fatalf("login = %d", res.StatusCode)
	}
	cookie := res.Header.Get("Set-Cookie")
	for _, want := range []string{"HttpOnly", "SameSite=Strict", "agentd_session="} {
		if !strings.Contains(cookie, want) {
			t.Fatalf("session cookie %q lacks %s", cookie, want)
		}
	}
	return c, body.CSRF
}

func send(t *testing.T, c *http.Client, method, url string, headers map[string]string) int {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestBrowserSessionNeedsCSRFForChanges(t *testing.T) {
	e := setup(t, airline.Script)
	if res, _ := http.Post(e.srv.URL+"/ui/session", "application/json", strings.NewReader(`{"token":"wrong"}`)); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d", res.StatusCode)
	}
	c, csrf := browser(t, e)
	if code := send(t, c, "GET", e.srv.URL+"/api/assignments", nil); code != http.StatusOK {
		t.Fatalf("read with session = %d", code)
	}
	stop := e.srv.URL + "/api/system/emergency-stop"
	if code := send(t, c, "POST", stop, nil); code != http.StatusUnauthorized {
		t.Fatalf("change without CSRF token = %d, want 401", code)
	}
	if code := send(t, c, "POST", stop, map[string]string{"X-CSRF-Token": csrf, "Origin": "http://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("cross-origin change = %d, want 403", code)
	}
	if code := send(t, c, "POST", stop, map[string]string{"X-CSRF-Token": csrf}); code != http.StatusOK {
		t.Fatalf("change with CSRF token = %d", code)
	}
	if code := send(t, c, "DELETE", e.srv.URL+"/ui/session", nil); code != http.StatusOK {
		t.Fatalf("logout = %d", code)
	}
	if code := send(t, c, "GET", e.srv.URL+"/api/assignments", nil); code != http.StatusUnauthorized {
		t.Fatalf("read after logout = %d, want 401", code)
	}
}

func TestUIIsServedWithAStrictPolicy(t *testing.T) {
	e := setup(t, airline.Script)
	res, err := http.Get(e.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	csp := res.Header.Get("Content-Security-Policy")
	if res.StatusCode != http.StatusOK || !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe") {
		t.Fatalf("ui = %d, csp %q", res.StatusCode, csp)
	}
	if code := send(t, http.DefaultClient, "GET", e.srv.URL+"/app.js", nil); code != http.StatusOK {
		t.Fatalf("app.js = %d", code)
	}
}

func post(t *testing.T, c *http.Client, url, body string, headers map[string]string) (int, *http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res, b
}

func TestLoginCodeSignsInOnce(t *testing.T) {
	e := setup(t, airline.Script)
	mint := e.srv.URL + "/api/ui/login-code"
	if code, _, _ := post(t, http.DefaultClient, mint, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("mint without credentials = %d, want 401", code)
	}
	b, csrf := browser(t, e)
	if code, _, _ := post(t, b, mint, "", map[string]string{"X-CSRF-Token": csrf}); code != http.StatusForbidden {
		t.Fatalf("mint with a browser session = %d, want 403", code)
	}
	status, _, body := post(t, http.DefaultClient, mint, "", map[string]string{"Authorization": "Bearer " + token})
	var minted struct{ Code string }
	if err := json.Unmarshal(body, &minted); err != nil || status != http.StatusOK || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(minted.Code) {
		t.Fatalf("mint with the token = %d %s", status, body)
	}

	if code, _, _ := post(t, http.DefaultClient, e.srv.URL+"/ui/session", `{"code":"`+minted.Code+`"}`,
		map[string]string{"Origin": "http://evil.example"}); code != http.StatusForbidden {
		t.Fatalf("cross-origin sign-in = %d, want 403", code)
	}
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	status, res, body := post(t, c, e.srv.URL+"/ui/session", `{"code":"`+minted.Code+`"}`, nil)
	var signed struct{ CSRF string }
	if err := json.Unmarshal(body, &signed); err != nil || status != http.StatusOK || signed.CSRF == "" {
		t.Fatalf("sign-in with the code = %d %s", status, body)
	}
	cookie := res.Header.Get("Set-Cookie")
	for _, want := range []string{"HttpOnly", "SameSite=Strict", "agentd_session="} {
		if !strings.Contains(cookie, want) {
			t.Fatalf("session cookie %q lacks %s", cookie, want)
		}
	}
	if code := send(t, c, "GET", e.srv.URL+"/api/assignments", nil); code != http.StatusOK {
		t.Fatalf("read after code sign-in = %d", code)
	}
	if code := send(t, c, "POST", e.srv.URL+"/api/system/emergency-stop", nil); code != http.StatusUnauthorized {
		t.Fatalf("change without CSRF after code sign-in = %d, want 401", code)
	}
	status, _, body = post(t, http.DefaultClient, e.srv.URL+"/ui/session", `{"code":"`+minted.Code+`"}`, nil)
	if status != http.StatusUnauthorized || !strings.Contains(string(body), "wrong token or expired link") {
		t.Fatalf("the code used again = %d %s, want 401", status, body)
	}
	if code, _, _ := post(t, http.DefaultClient, e.srv.URL+"/ui/session", `{"code":"`+minted.Code+`","token":"`+token+`"}`, nil); code != http.StatusUnauthorized {
		t.Fatalf("code and token together = %d, want 401", code)
	}
}
