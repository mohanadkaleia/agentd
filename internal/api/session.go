package api

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "agentd_session"
	csrfHeader    = "X-CSRF-Token"
	sessionTTL    = 12 * time.Hour
	maxSessions   = 20
	loginCodeTTL  = time.Minute
)

//go:embed ui
var uiFiles embed.FS

type session struct {
	csrf    string
	expires time.Time
}

type sessions struct {
	mu   sync.Mutex
	byID map[string]session
	// codes are single-use login codes, minted for a bearer-token caller, by expiry.
	codes map[string]time.Time
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *sessions) create(now time.Time) (string, session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID == nil {
		s.byID = map[string]session{}
	}
	for id, v := range s.byID {
		if now.After(v.expires) {
			delete(s.byID, id)
		}
	}
	for len(s.byID) >= maxSessions {
		var oldest string
		for id, v := range s.byID {
			if oldest == "" || v.expires.Before(s.byID[oldest].expires) {
				oldest = id
			}
		}
		delete(s.byID, oldest)
	}
	id, v := randomHex(32), session{csrf: randomHex(32), expires: now.Add(sessionTTL)}
	s.byID[id] = v
	return id, v
}

// mintCode returns a new single-use login code that works for loginCodeTTL.
func (s *sessions) mintCode(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.codes == nil {
		s.codes = map[string]time.Time{}
	}
	for c, expires := range s.codes {
		if now.After(expires) {
			delete(s.codes, c)
		}
	}
	for len(s.codes) >= maxSessions {
		var oldest string
		for c, expires := range s.codes {
			if oldest == "" || expires.Before(s.codes[oldest]) {
				oldest = c
			}
		}
		delete(s.codes, oldest)
	}
	c := randomHex(32)
	s.codes[c] = now.Add(loginCodeTTL)
	return c
}

// takeCode reports whether code is a live login code, and uses it up either way.
func (s *sessions) takeCode(code string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	expires, found := s.codes[code]
	delete(s.codes, code)
	return found && !now.After(expires)
}

func (s *sessions) get(r *http.Request, now time.Time) (string, session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", session{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.byID[c.Value]
	if !ok || now.After(v.expires) {
		return "", session{}, false
	}
	return c.Value, v, true
}

func (s *sessions) drop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, id)
}

func (s *Server) bearer(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return s.Token != "" && ok && subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) == 1
}

func (s *Server) cookieAuth(r *http.Request) bool {
	_, v, ok := s.sessions.get(r, time.Now())
	if !ok {
		return false
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(v.csrf)) == 1
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	// Secure only over TLS: the UI is also served over plain HTTP on localhost and Tailscale,
	// where a Secure cookie would never be sent back.
	//nolint:gosec // G124: HttpOnly and SameSite=Strict are set; Secure is set whenever the request came over TLS
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		Token string `json:"token"`
		Code  string `json:"code"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	now := time.Now()
	token := strings.TrimSpace(body.Token)
	valid := false
	switch {
	case token != "" && body.Code == "":
		valid = s.Token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.Token)) == 1
	case body.Code != "" && token == "":
		valid = s.sessions.takeCode(body.Code, now)
	}
	if !valid {
		time.Sleep(500 * time.Millisecond)
		return statusError{http.StatusUnauthorized, "wrong token or expired link"}
	}
	id, v := s.sessions.create(now)
	setSessionCookie(w, r, id, int(sessionTTL.Seconds()))
	return ok(w, map[string]string{"csrf": v.csrf})
}

// loginCode mints a single-use sign-in code for the browser. Only a bearer-token caller
// (the CLI) may mint one, so a browser session cannot extend itself through it.
func (s *Server) loginCode(w http.ResponseWriter, r *http.Request) error {
	if !s.bearer(r) {
		return statusError{http.StatusForbidden, "a login code needs the API token"}
	}
	return ok(w, map[string]string{"code": s.sessions.mintCode(time.Now())})
}

func (s *Server) currentSession(w http.ResponseWriter, r *http.Request) error {
	_, v, found := s.sessions.get(r, time.Now())
	if !found {
		return statusError{http.StatusUnauthorized, "not signed in"}
	}
	return ok(w, map[string]string{"csrf": v.csrf})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	if id, _, found := s.sessions.get(r, time.Now()); found {
		s.sessions.drop(id)
	}
	setSessionCookie(w, r, "", -1)
	return ok(w, map[string]string{"status": "signed out"})
}

func (s *Server) sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return origin == "" || strings.TrimPrefix(strings.TrimPrefix(origin, "http://"), "https://") == r.Host
}

func uiHandler() http.Handler {
	static, _ := fs.Sub(uiFiles, "ui")
	files := http.FileServer(http.FS(static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; "+
			"base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})
}
