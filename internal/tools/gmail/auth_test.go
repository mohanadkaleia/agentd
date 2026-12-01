package gmail

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestAuthorizeUsesPKCEAndChecksState(t *testing.T) {
	var gotVerifier string
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotVerifier = r.Form.Get("code_verifier")
		if r.Form.Get("code") != "the-code" {
			http.Error(w, "bad code", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "refresh_token": "rt", "token_type": "Bearer", "expires_in": 3600}) // a failed write only means the client went away
	}))
	defer tokenSrv.Close()
	endpoint := oauth2.Endpoint{AuthURL: "https://accounts.example/auth", TokenURL: tokenSrv.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	browser := func(state string) func(string) error {
		return func(authURL string) error {
			u, _ := url.Parse(authURL)
			q := u.Query()
			if q.Get("code_challenge_method") != "S256" || q.Get("access_type") != "offline" || q.Get("scope") == "" {
				t.Errorf("auth url = %s", authURL)
			}
			if state == "" {
				state = q.Get("state")
			}
			go func() {
				// The listener may already be closed when the state is refused; the
				// outcome is checked through authorize's result, not this request.
				resp, err := http.Get(q.Get("redirect_uri") + "?code=the-code&state=" + url.QueryEscape(state))
				if err == nil {
					resp.Body.Close()
				}
			}()
			return nil
		}
	}

	creds, err := authorize(ctx, Credentials{ClientID: "id", ClientSecret: "secret"}, endpoint, browser(""))
	if err != nil {
		t.Fatal(err)
	}
	if creds.RefreshToken != "rt" || gotVerifier == "" {
		t.Fatalf("refresh=%q verifier=%q", creds.RefreshToken, gotVerifier)
	}

	if _, err := authorize(ctx, Credentials{ClientID: "id", ClientSecret: "secret"}, endpoint, browser("forged")); err == nil {
		t.Fatal("a callback with the wrong state was accepted")
	}
}

func TestTokenRefreshThatNeverAnswersFails(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs first, so Close does not wait on a blocked handler

	creds := Credentials{ClientID: "EXAMPLE-client", ClientSecret: "EXAMPLE-secret", RefreshToken: "EXAMPLE-refresh"}
	client := creds.httpClient(context.Background(), oauth2.Endpoint{TokenURL: srv.URL}, 100*time.Millisecond)

	errs := make(chan error, 1)
	go func() {
		resp, err := client.Get(srv.URL + "/gmail")
		if err == nil {
			resp.Body.Close()
		}
		errs <- err
	}()
	select {
	case err := <-errs:
		if err == nil {
			t.Fatal("a request whose token refresh never answered succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a token refresh that never answers was not given up")
	}
}

func TestHTTPClientLimitsGmailRequests(t *testing.T) {
	creds := Credentials{ClientID: "EXAMPLE-client", ClientSecret: "EXAMPLE-secret", RefreshToken: "EXAMPLE-refresh"}
	if got := creds.HTTPClient(context.Background()).Timeout; got != requestTimeout {
		t.Fatalf("timeout = %v, want %v", got, requestTimeout)
	}
}

func TestTokenRefreshDoesNotFollowRedirects(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"EXAMPLE-access","token_type":"Bearer","expires_in":3600}`)) // a failed write only means the client went away
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			http.Redirect(w, r, other.URL+"/token", http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(srv.Close)

	creds := Credentials{ClientID: "EXAMPLE-client", ClientSecret: "EXAMPLE-secret", RefreshToken: "EXAMPLE-refresh"}
	client := creds.httpClient(context.Background(), oauth2.Endpoint{TokenURL: srv.URL + "/token"}, 5*time.Second)
	resp, err := client.Get(srv.URL + "/gmail")
	if err == nil {
		resp.Body.Close()
		t.Fatal("a request whose token endpoint redirected elsewhere succeeded")
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("the redirect target received %d token requests", n)
	}
}
