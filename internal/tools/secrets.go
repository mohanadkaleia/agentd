package tools

import (
	"regexp"
	"strings"
)

// keyWords mark a secret anywhere in a key; shortWords only as a whole part of one, so
// "author", "passenger" and "passport" are not keys of a secret but "auth" and "x-auth" are.
const (
	keyWords   = `token|secret|passw|passphrase|api[ _-]?key|access[ _-]?key|account[ _-]?key|authorization|cookie|credential|private[ _-]?key|bearer|(?:amz|goog)-signature`
	shortWords = `auth|pwd|pass`
)

var secretKey = regexp.MustCompile(`(?i)(?:` + keyWords + `)|(?:^|[^a-z0-9])(?:` + shortWords + `)(?:$|[^a-z0-9])`)

// secretHeader finds the value of a header-like key (Authorization, Cookie, Set-Cookie,
// Proxy-Authorization) in running text. The value runs to the end of the line: schemes and
// cookie lists are not enumerated, so a one-line step note loses whatever follows the
// header.
var secretHeader = regexp.MustCompile(`(?i)([\w-]*(?:authorization|cookie)[\w-]*[\\"']*\s*[:=]\s*)[^\r\n]+`)

// secretText finds a value that follows any other secret-looking word, or "key" or "sig" as
// a query parameter, and ":" or "=" (also URL-encoded, and a scheme word such as Basic, if there is
// one), or the word Bearer. A value that opens an object hides the rest of its line. A value
// may be quoted, or quoted with backslash-escaped quotes as in JSON inside a string; a quoted
// value may hold escaped quotes, and one that is never closed runs to the end of the text: a
// step note can be cut in the middle of it.
var secretText = regexp.MustCompile(`(?i)((?:[\w-]*(?:` + keyWords + `)[\w-]*|(?:^|[^a-z0-9])(?:` + shortWords + `)(?:[_-][\w-]*)?|[?&](?:key|sig))` +
	`[\\"']*\s*(?:[:=]|%3[ad])\s*(?:(?:bearer|basic|digest|token)\s+)?|bearer\s+)` +
	`(\{[^\r\n]*|\\"(?:\\\\.|\\[^"\\]|[^\\])*?(?:\\"|$)|"(?:\\.|[^"\\])*(?:"|$)|'(?:\\.|[^'\\])*(?:'|$)|\S+)`)

// secretShape finds a bare token by the shape its issuer gives it: GitHub, OpenAI,
// Anthropic, Stripe, Slack, GitLab and npm keys, AWS access key ids, Google API keys and JWTs.
var secretShape = regexp.MustCompile(`\b(?:gh[opusr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,}|sk-[A-Za-z0-9_-]{20,}|` +
	`[sr]k_(?:live|test)_[A-Za-z0-9]{16,}|xox[abposr]-[A-Za-z0-9-]{10,}|glpat-[A-Za-z0-9_-]{20,}|npm_[A-Za-z0-9]{36}\b|` +
	`(?:AKIA|ASIA)[0-9A-Z]{16}\b|AIza[0-9A-Za-z_-]{35}|eyJ[\w-]{8,}\.eyJ[\w-]{8,}\.[\w-]{8,})`)

// secretPEM finds a private key block, to its end line or, cut off, to the end of the text.
var secretPEM = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)

// secretEnv finds the value of an environment variable named like a key or a token:
// STRIPE_KEY=..., GH_PAT=.... Only upper case and "=", so "sort_key: date" stays.
var secretEnv = regexp.MustCompile(`\b([A-Z][A-Z0-9]*(?:_[A-Z0-9]+)*_(?:KEY|PAT)=)\S+`)

// secretURL finds the password in a URL's user:password@ part (not a port followed by an
// address in the query or fragment); secretUser the one in curl's -u user:password.
var (
	secretURL  = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s/@:]*:)[^\s/@?#]+@`)
	secretUser = regexp.MustCompile(`(\bcurl\s(?:[^\r\n]*?\s)?(?:-u|--user)[ =]?[^\s:]*:)\S+`)
)

// secretProse finds a password told in a sentence. A value of only lowercase letters is kept:
// "the password is incorrect" says nothing secret.
var secretProse = regexp.MustCompile(`(?i)\bpass(?:word|phrase|code)\s+(?:is|was)\s*:?\s+(\S+)`)

// Scrub hides secrets in running text: values of secret-looking keys and headers, Bearer
// tokens, passwords in URLs and sentences, private key blocks, and tokens by their shape.
// It is best effort.
func Scrub(s string) string {
	s = secretPEM.ReplaceAllString(s, "[redacted]")
	s = secretShape.ReplaceAllString(s, "[redacted]")
	s = secretEnv.ReplaceAllString(s, "${1}[redacted]")
	s = secretURL.ReplaceAllString(s, "${1}[redacted]@")
	s = secretUser.ReplaceAllString(s, "${1}[redacted]")
	s = secretHeader.ReplaceAllString(s, "${1}[redacted]")
	s = secretText.ReplaceAllString(s, "${1}[redacted]")
	return secretProse.ReplaceAllStringFunc(s, func(m string) string {
		at := secretProse.FindStringSubmatchIndex(m)
		value := strings.TrimRight(m[at[2]:], ".,;:!?)\"'")
		if strings.Trim(value, "abcdefghijklmnopqrstuvwxyz") == "" {
			return m
		}
		return m[:at[2]] + "[redacted]" + m[at[2]+len(value):]
	})
}

// SecretKey reports whether a key name looks like it holds a secret.
func SecretKey(k string) bool {
	return secretKey.MatchString(k)
}
