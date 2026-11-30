package tools

import (
	"strings"
	"testing"
)

// The secrets below are fake: EXAMPLE values, only shaped like real ones where a rule needs it.
func TestScrub(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"https://admin:EXAMPLEpw1@host.example/x", "https://admin:[redacted]@host.example/x"},
		{"postgres://u:EXAMPLEpw1@db.example:5432/x", "postgres://u:[redacted]@db.example:5432/x"},
		{"curl -u admin:EXAMPLEpw1 https://api.example", "curl -u admin:[redacted] https://api.example"},
		{"GET https://maps.example/api?key=EXAMPLEkey1&q=1", "GET https://maps.example/api?key=[redacted]"},
		{"auth: EXAMPLE1", "auth: [redacted]"},
		{`{"auth":"EXAMPLE1"}`, `{"auth":[redacted]}`},
		{"pwd=EXAMPLE1 and pass=EXAMPLE2", "pwd=[redacted] and pass=[redacted]"},
		{"passphrase: EXAMPLE1", "passphrase: [redacted]"},
		{"aws_access_key_id=EXAMPLE1", "aws_access_key_id=[redacted]"},
		{"x-auth-header: EXAMPLE1", "x-auth-header: [redacted]"},
		{"use ghp_EXAMPLE0123456789abcdefghijklmnopqrstu now", "use [redacted] now"},
		{"github_pat_EXAMPLE0123456789abcdefghij", "[redacted]"},
		{"sk-ant-api03-EXAMPLEabcdefghijklmnop", "[redacted]"},
		{"key sk-proj-EXAMPLEabcdefghijklmnop.", "key [redacted]."},
		{"id AKIAIOSFODNN7EXAMPLE", "id [redacted]"},
		{"AIzaEXAMPLE0123456789abcdefghijklmnopqr", "[redacted]"},
		{"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJFWEFNUExFIn0.EXAMPLEsignatureEXAMPLE ok", "jwt [redacted] ok"},
		{"the password is hunter2.", "the password is [redacted]"},
		{"The passcode was: EXAMPLE", "The passcode was: [redacted]"},
		{"api_key%3DEXAMPLE1%26x%3D1", "api_key%3D[redacted]"},
		{`Result: {"token": {"value": "EXAMPLE1"}}`, `Result: {"token": [redacted]`},
		{"Authorization: Bearer EXAMPLE1\nnext line", "Authorization: [redacted]\nnext line"},
	} {
		if got := Scrub(tc.in); got != tc.want {
			t.Errorf("Scrub(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, in := range []string{
		"I asked for authorization from the owner.", "passenger: Jane", "passport: X1", "authored: Jane", "author: Jane",
		"https://example.com:8080/a@b", "https://example.com/@user", "mailto:a@b.c",
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFQ==", "desk-abcdefghijklmnopqrstuvwxyz", "compass=north", "bypass: true",
		"passages: 5", "the password is incorrect.", "the password is required", "The basic idea is to use a token to digest the page.",
	} {
		if got := Scrub(in); got != in {
			t.Errorf("Scrub(%q) = %q, want it unchanged", in, got)
		}
	}
}

func TestSecretKey(t *testing.T) {
	for key, want := range map[string]bool{
		"auth": true, "pwd": true, "pass": true, "aws_access_key_id": true, "x-auth": true, "passphrase": true, "api_key": true,
		"Authorization": true, "author": false, "passenger": false, "passport": false, "passages": false, "authored": false,
		"oauth": false, "bypass": false, "key": false, "name": false,
	} {
		if got := SecretKey(key); got != want {
			t.Errorf("SecretKey(%q) = %v, want %v", key, got, want)
		}
	}
}

func BenchmarkScrub(b *testing.B) {
	line := "Reading the page about flights and refunds; token count 5, https://example.com/a?b=c passenger info, " +
		"author: Jane, the password is required. {\"note\": \"ok\"} eyJ.short sk-short AKIA "
	s := strings.Repeat(line, (1<<20)/len(line)+1)[:1<<20]
	b.SetBytes(int64(len(s)))
	for b.Loop() {
		Scrub(s)
	}
}
