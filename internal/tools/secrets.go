package tools

import (
	"regexp"
	"strings"
)

// quote is a quote around a key: ' or ", backslash-escaped, URL-encoded once or twice
// (%22, %2522, %27), or an HTML entity (&quot;, &apos;, &#34;, &#39;, &#x22;, &#x27;).
// keyWords mark a secret anywhere in a key; shortWords only as a whole part of one, so
// "author", "passenger" and "passport" are not keys of a secret but "auth" and "x-auth" are.
const (
	quote      = `(?:[\\"']|%(?:25)?2[27]|&(?:quot|apos|#0*3[49]|#x0*2[27]);)`
	keyWords   = `token|secret|passw|passphrase|api[ _-]?key|access[ _-]?key|account[ _-]?key|authorization|cookie|credential|private[ _-]?key|bearer|(?:amz|goog)-signature`
	shortWords = `auth|pwd|pass`
)

var secretKey = regexp.MustCompile(`(?i)(?:` + keyWords + `)|(?:^|[^a-z0-9])(?:` + shortWords + `)(?:$|[^a-z0-9])`)

// secretHeader finds the value of a header-like key (Authorization, Cookie, Set-Cookie,
// Proxy-Authorization) in running text, after ":", "=" or "=>", also with a quoted key or
// a PHP array key ($h['Authorization'] =). The value runs to the end of the line: schemes and
// cookie lists are not enumerated, so a one-line step note loses whatever follows the
// header.
var secretHeader = regexp.MustCompile(`(?i)([\w-]*(?:authorization|cookie)[\w-]*` + quote + `*\]?\s*(?:=>|[:=])\s*)[^\r\n]+`)

// secretText finds a value that follows any other secret-looking word, or "key" or "sig" as
// a query parameter, and "=>", ":" or "=" (the last two also URL-encoded once or twice), and
// a scheme word such as Basic, if there is one; or the word Bearer. The key may be in quotes
// (see quote) or end a PHP array key ($a['api_key'] =). A value already [redacted] is kept,
// so a second scrub changes nothing. Text stuck to the end of any value, up to a space, a
// quote or one of ,;)}]&, is hidden with it, so the first scrub is final. A list value is
// hidden to its "]", skipping one inside an item quoted on the same line (a lone quote, as
// in "it's", is an ordinary character), or to the end of its line. A value
// that opens an object hides the rest of its line or, when the "{" ends the line, the lines
// to the first "}" and the rest of that line; with no "}" it hides the rest of the text. A
// value in HTML-entity quotes runs to the next entity quote of the same kind (&quot; or
// &apos;, in any spelling) on its line, or to the end of the line. A value may be quoted, or quoted
// with backslash-escaped quotes as in JSON inside a string; a quoted value may hold escaped
// quotes, and one that is never closed runs to the end of the text: a step note can be cut in
// the middle of it.
var secretText = regexp.MustCompile(`(?i)((?:[\w-]*(?:` + keyWords + `)[\w-]*|(?:^|[^a-z0-9])(?:` + shortWords + `)(?:[_-][\w-]*)?|[?&](?:key|sig))` +
	quote + `*\]?\s*(?:=>|[:=]|%(?:25)?3[ad])\s*(?:(?:bearer|basic|digest|token)\s+)?|bearer\s+)` +
	`((?:\[redacted\]|\[(?:"(?:\\.|[^"\\\r\n])*"|'(?:\\.|[^'\\\r\n])*'|[^\]\r\n])*\]?|\{(?:[ \t]*\r?\n[^}]*\}?[^\r\n]*|[^\r\n]*)|&(?:quot|#0*34|#x0*22);(?:[^\r\n]*?&(?:quot|#0*34|#x0*22);|[^\r\n]*)|&(?:apos|#0*39|#x0*27);(?:[^\r\n]*?&(?:apos|#0*39|#x0*27);|[^\r\n]*)|\\"(?:\\\\.|\\[^"\\]|[^\\])*?(?:\\"|$)|"(?:\\.|[^"\\])*(?:"|$)|'(?:\\.|[^'\\])*(?:'|$)|\S+)[^\s,;)}\]"'&]*)`)

// secretShape finds a bare token by the shape its issuer gives it: GitHub, OpenAI,
// Anthropic, Stripe, Slack, GitLab and npm keys, AWS access key ids, Google API keys and JWTs.
var secretShape = regexp.MustCompile(`\b(?:gh[opusr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,}|sk-[A-Za-z0-9_-]{20,}|` +
	`[sr]k_(?:live|test)_[A-Za-z0-9]{16,}|xox[abprse]-[A-Za-z0-9-]{10,}|glpat-[A-Za-z0-9_-]{20,}|npm_[A-Za-z0-9]{36}\b|` +
	`(?:AKIA|ASIA)[0-9A-Z]{16}\b|AIza[0-9A-Za-z_-]{35}|eyJ[\w-]{8,}\.eyJ[\w-]{8,}\.[\w-]{8,})`)

// secretPEM finds a private key block (PEM or PGP, any case), to its end line or, cut off,
// to the end of the text.
var secretPEM = regexp.MustCompile(`(?is)-----BEGIN [A-Z ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z ]*PRIVATE KEY(?: BLOCK)?-----|$)`)

// envName is an environment variable named like a key or a token: STRIPE_KEY, GH_PAT. Only
// upper case, so "sort_key" stays.
const envName = `[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)*_(?:KEY|PAT)`

// secretEnv finds the value of such a variable set with "=", so "SORT_KEY: date" stays;
// secretEnvName tells SecretKey that a name is one.
var (
	secretEnv     = regexp.MustCompile(`\b(` + envName + `=)\S+`)
	secretEnvName = regexp.MustCompile(`^` + envName + `$`)
)

// secretURL finds the password in a URL's user:password@ part, to the last "@" before the
// path, query or fragment, so a password may hold "@"; portQuery tells a port followed by an
// address in the query or fragment (host:3000?email=a@b) from a password. secretUser finds
// the one in curl's -u user:password, also on a continued line. secretMySQL finds the one in
// a mysql, mysqldump, mysqladmin or mariadb command's -ppassword, quoted or not, also on a
// continued line but not past a ";", "&" or "|" into the next command; a quoted earlier
// argument (-e "SELECT 1;") is skipped whole. dockerPort keeps a port mapping (docker run
// --name mysql -p3306:3306). secretFlag finds the value, quoted or not, after a password,
// token, API key or secret flag in any case (--password x, --client_secret x), but not after
// --password-stdin, before another flag, or before a redirect or pipe (--with-token < file).
var (
	secretURL   = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s/@:]*:)([^\s/@]+(?:@[^\s/@?#]*)*)@`)
	portQuery   = regexp.MustCompile(`^[0-9]+[?#]`)
	secretUser  = regexp.MustCompile(`(\bcurl\s(?:(?:[^\r\n]|\\\r?\n)*?\s)?(?:-u|--user)[ =]?[^\s:]*:)\S+`)
	secretMySQL = regexp.MustCompile(`(\b(?:mysql|mysqldump|mysqladmin|mariadb)\s(?:(?:"[^"\r\n]*"|'[^'\r\n]*'|[^;&|\r\n"']|\\\r?\n)*?\s)?-p)("[^"\r\n]*"?|'[^'\r\n]*'?|\S+)`)
	dockerPort  = regexp.MustCompile(`^[0-9.]+:[0-9]`)
	secretFlag  = regexp.MustCompile(`(?i)(--(?:[a-z]+[-_])*(?:password|passwd|token|api[-_]?key)|--[a-z]+[-_]secret)([ \t]+)("[^"\r\n]*"?|'[^'\r\n]*'?|[^\s<>|-]\S*)`)
)

// secretProse finds a password told in a sentence, quoted or as one word. A quote that is
// never closed runs to the end of its line. A word of only lowercase letters is kept: "the
// password is incorrect" says nothing secret.
var secretProse = regexp.MustCompile(`(?i)\bpass(?:word|phrase|code)\s+(?:is|was)\s*:?\s+("[^"\r\n]*"?|'[^'\r\n]*'?|\S+)`)

// Scrub hides secrets in running text: values of secret-looking keys and headers, Bearer
// tokens, passwords in URLs and sentences, private key blocks, and tokens by their shape.
// It is best effort.
func Scrub(s string) string {
	s = secretPEM.ReplaceAllString(s, "[redacted]")
	s = secretShape.ReplaceAllString(s, "[redacted]")
	s = secretEnv.ReplaceAllString(s, "${1}[redacted]")
	s = secretURL.ReplaceAllStringFunc(s, func(m string) string {
		at := secretURL.FindStringSubmatchIndex(m)
		if portQuery.MatchString(m[at[4]:at[5]]) {
			return m
		}
		return m[:at[3]] + "[redacted]@" + m[at[5]+1:]
	})
	s = secretUser.ReplaceAllString(s, "${1}[redacted]")
	s = secretMySQL.ReplaceAllStringFunc(s, func(m string) string {
		at := secretMySQL.FindStringSubmatchIndex(m)
		if dockerPort.MatchString(m[at[4]:]) {
			return m
		}
		return m[:at[3]] + "[redacted]"
	})
	s = secretFlag.ReplaceAllString(s, "${1}${2}[redacted]")
	s = secretHeader.ReplaceAllString(s, "${1}[redacted]")
	s = secretText.ReplaceAllString(s, "${1}[redacted]")
	return secretProse.ReplaceAllStringFunc(s, func(m string) string {
		at := secretProse.FindStringSubmatchIndex(m)
		if c := m[at[2]]; c == '"' || c == '\'' {
			return m[:at[2]] + "[redacted]"
		}
		value := strings.TrimRight(m[at[2]:], ".,;:!?)\"'")
		if strings.Trim(value, "abcdefghijklmnopqrstuvwxyz") == "" {
			return m
		}
		return m[:at[2]] + "[redacted]" + m[at[2]+len(value):]
	})
}

// SecretKey reports whether a key name looks like it holds a secret.
func SecretKey(k string) bool {
	return secretKey.MatchString(k) || secretEnvName.MatchString(k)
}
