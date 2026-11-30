package tools

import (
	"regexp"
	"strings"
)

// keyWords mark a secret anywhere in a key; shortWords only as a whole part of one, so
// "author", "passenger" and "passport" are not keys of a secret but "auth" and "x-auth" are.
const (
	keyWords   = `token|secret|passw|passphrase|api[ _-]?key|access[ _-]?key|authorization|cookie|credential|private[ _-]?key|bearer`
	shortWords = `auth|pwd|pass`
)

var secretKey = regexp.MustCompile(`(?i)(?:` + keyWords + `)|(?:^|[^a-z0-9])(?:` + shortWords + `)(?:$|[^a-z0-9])`)

// secretHeader finds the value of a header-like key (Authorization, Cookie, Set-Cookie,
// Proxy-Authorization) in running text. The value runs to the end of the line: schemes and
// cookie lists are not enumerated, so a one-line step note loses whatever follows the
// header.
var secretHeader = regexp.MustCompile(`(?i)([\w-]*(?:authorization|cookie)[\w-]*[\\"']*\s*[:=]\s*)[^\r\n]+`)

// secretText finds a value that follows any other secret-looking word, or "key" as a query
// parameter, and ":" or "=" (also URL-encoded, and a scheme word such as Basic, if there is
// one), or the word Bearer. A value that opens an object hides the rest of its line. A value
// may be quoted, or quoted with backslash-escaped quotes as in JSON inside a string; a quoted
// value may hold escaped quotes, and one that is never closed runs to the end of the text: a
// step note can be cut in the middle of it.
var secretText = regexp.MustCompile(`(?i)((?:[\w-]*(?:` + keyWords + `)[\w-]*|(?:^|[^a-z0-9])(?:` + shortWords + `)(?:[_-][\w-]*)?|[?&]key)` +
	`[\\"']*\s*(?:[:=]|%3[ad])\s*(?:(?:bearer|basic|digest|token)\s+)?|bearer\s+)` +
	`(\{[^\r\n]*|\\"(?:\\\\.|\\[^"\\]|[^\\])*?(?:\\"|$)|"(?:\\.|[^"\\])*(?:"|$)|'(?:\\.|[^'\\])*(?:'|$)|\S+)`)

// secretShape finds a bare token by the shape its issuer gives it: GitHub, OpenAI and
// Anthropic keys, AWS access key ids, Google API keys and JWTs.
var secretShape = regexp.MustCompile(`\b(?:gh[opusr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,}|sk-[A-Za-z0-9_-]{20,}|` +
	`(?:AKIA|ASIA)[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{35}|eyJ[\w-]{8,}\.eyJ[\w-]{8,}\.[\w-]{8,})`)

// secretURL finds the password in a URL's user:password@ part; secretUser the one in
// curl's -u user:password.
var (
	secretURL  = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s/@:]*:)[^\s/@]+@`)
	secretUser = regexp.MustCompile(`((?:^|\s)(?:-u|--user)[ =][^\s:]*:)\S+`)
)

// secretProse finds a password told in a sentence. A value of only lowercase letters is kept:
// "the password is incorrect" says nothing secret.
var secretProse = regexp.MustCompile(`(?i)\bpass(?:word|phrase|code)\s+(?:is|was)\s*:?\s+(\S+)`)

// Scrub hides secrets in running text: values of secret-looking keys and headers, Bearer
// tokens, passwords in URLs and sentences, and tokens by their shape. It is best effort.
func Scrub(s string) string {
	s = secretShape.ReplaceAllString(s, "[redacted]")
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
		return m[:at[2]] + "[redacted]"
	})
}

// SecretKey reports whether a key name looks like it holds a secret.
func SecretKey(k string) bool {
	return secretKey.MatchString(k)
}
