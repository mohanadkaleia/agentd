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
		{"the password is hunter2.", "the password is [redacted]."},
		{"curl -uadmin:EXAMPLEpw1 x", "curl -uadmin:[redacted] x"},
		{"curl -s --user=admin:EXAMPLEpw1 x", "curl -s --user=admin:[redacted] x"},
		{"id AKIAIOSFODNN7EXAMPLE.", "id [redacted]."},
		{"key -----BEGIN RSA PRIVATE KEY-----\nMIIEXAMPLE\n-----END RSA PRIVATE KEY----- done", "key [redacted] done"},
		{"cut -----BEGIN PRIVATE KEY-----\nMIIEXAMPLE", "cut [redacted]"},
		{"stripe sk_test_EXAMPLEEXAMPLE0000 and rk_test_EXAMPLEEXAMPLE0000", "stripe [redacted] and [redacted]"},
		{"slack xoxb-EXAMPLE-0000", "slack [redacted]"},
		{"gitlab glpat-EXAMPLEEXAMPLEEXAMPLE", "gitlab [redacted]"},
		{"npm npm_EXAMPLE00000000000000000000000000000 ok", "npm [redacted] ok"},
		{"AccountKey=EXAMPLE1;EndpointSuffix=core.windows.net", "AccountKey=[redacted]"},
		{"https://b.example/o?X-Amz-Signature=EXAMPLE1", "https://b.example/o?X-Amz-Signature=[redacted]"},
		{"https://b.example/o?x-goog-signature=EXAMPLE1", "https://b.example/o?x-goog-signature=[redacted]"},
		{"https://a.example/c?sv=2020&sig=EXAMPLE1", "https://a.example/c?sv=2020&sig=[redacted]"},
		{"STRIPE_KEY=EXAMPLE1 and GH_PAT=EXAMPLE2", "STRIPE_KEY=[redacted] and GH_PAT=[redacted]"},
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
		"http://localhost:3000?email=jane@example.com", "https://h:8080/p#a@b", "docker run -u 1000:1000 img", "curl https://x-ua.example/a:b",
		"ASIAPACIFICHEADQUARTERS", "-----BEGIN CERTIFICATE-----\nMIIEXAMPLE\n-----END CERTIFICATE-----",
		"account keys are rotated monthly", "signature: Best regards, Jane", "design=1", "https://a.example/?signup=1",
		"PRIMARY KEY (id)", "sort_key: date", "idempotency_key=abc", "SORT_KEY: date",
		"passages: 5", "the password is incorrect.", "the password is required", "The basic idea is to use a token to digest the page.",
	} {
		if got := Scrub(in); got != in {
			t.Errorf("Scrub(%q) = %q, want it unchanged", in, got)
		}
	}
}

// Each of these rows is also scrubbed twice, to show a second pass changes nothing.
func TestScrubIsStable(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`the password is 'correct horse battery staple' ok`, "the password is [redacted] ok"},
		{`the password is "hunter 2X9q" ok`, "the password is [redacted] ok"},
		{"the password is hunter2.", "the password is [redacted]."},
		{"curl \\\n  -u admin:EXAMPLEpw1 \\\n  https://x", "curl \\\n  -u admin:[redacted] \\\n  https://x"},
		{"curl -X POST https://x \\\n  -u admin:EXAMPLEpw1", "curl -X POST https://x \\\n  -u admin:[redacted]"},
		{"curl x \\\r\n -u a:EXAMPLEpw1", "curl x \\\r\n -u a:[redacted]"},
		{"curl -u admin:EXAMPLEpw1 x", "curl -u admin:[redacted] x"},
		{"curl -uadmin:EXAMPLEpw1 x", "curl -uadmin:[redacted] x"},
		{"curl -s --user=admin:EXAMPLEpw1 x", "curl -s --user=admin:[redacted] x"},
		{"postgres://u:p#EXAMPLEpw1@db/x", "postgres://u:[redacted]@db/x"},
		{"https://u:pa?EXAMPLEpw1@host/x", "https://u:[redacted]@host/x"},
		{"https://admin:EXAMPLEpw1@host", "https://admin:[redacted]@host"},
		{"xoxb-1234567890-abcdef", "[redacted]"},
		{"xoxp-1234567890-abc", "[redacted]"},
		{"xoxe-1-abcdefghijkl", "[redacted]"},
		{"xoxs-1234567890ab", "[redacted]"},
		{"a -----BEGIN PGP PRIVATE KEY BLOCK-----\nEXAMPLE\n-----END PGP PRIVATE KEY BLOCK----- b", "a [redacted] b"},
		{"-----begin private key-----\nEXAMPLE\n-----end private key----- b", "[redacted] b"},
		{"-----BEGIN RSA PRIVATE KEY-----\nEXAMPLE cut", "[redacted]"},
		{`the password is 'correct horse battery`, "the password is [redacted]"},
		{"the password is \"correct horse\nnext line", "the password is [redacted]\nnext line"},
		{`'password' => 'EXAMPLEpw1'`, `'password' => [redacted]`},
		{`:token => 'EXAMPLE1'`, `:token => [redacted]`},
		{"mysql -u root -pEXAMPLEpw1 db", "mysql -u root -p[redacted] db"},
		{"mysqldump \\\n  -pEXAMPLEpw1 db", "mysqldump \\\n  -p[redacted] db"},
		{"app --password EXAMPLEpw1 --x", "app --password [redacted] --x"},
		{"gh --token EXAMPLE1", "gh --token [redacted]"},
		{"vault --client-secret EXAMPLE1", "vault --client-secret [redacted]"},
		{"api_key%253DEXAMPLE1%2526x", "api_key%253D[redacted]"},
		{"{&quot;token&quot;:&quot;EXAMPLE1&quot;}", "{&quot;token&quot;:[redacted]}"},
		{"{&#34;password&#34;: &#34;EXAMPLE1&#34;}", "{&#34;password&#34;: [redacted]}"},
		{"%22token%22%3A%22EXAMPLE1%22", "%22token%22%3A[redacted]"},
		{"https://u:p@ssEXAMPLE@host/x", "https://u:[redacted]@host/x"},
		{"postgres://u:a@b@c@db:5432/x", "postgres://u:[redacted]@db:5432/x"},
		{"https://u:p@ss@host", "https://u:[redacted]@host"},
		{"https://u:EXAMPLE@host?email=a@b.c", "https://u:[redacted]@host?email=a@b.c"},
		{"https://u:EXAMPLE@host#a@b", "https://u:[redacted]@host#a@b"},
		{"\"token\": {\n  \"value\": \"EXAMPLE1\"\n}\nafter", "\"token\": [redacted]\nafter"},
		{"{&quot;Authorization&quot;: &quot;Bearer SECRETX&quot;}", "{&quot;Authorization&quot;: [redacted]"},
		{"&#34;token&#34;: &#34;Bearer SECRETX&#34;, &#34;a&#34;: 1", "&#34;token&#34;: [redacted], &#34;a&#34;: 1"},
		{"&quot;password&quot;: &quot;correct horse&quot; ok", "&quot;password&quot;: [redacted] ok"},
		{"&quot;password&quot;: &quot;correct horse\nnext", "&quot;password&quot;: [redacted]\nnext"},
		{"{&#x27;token&#x27;: &#x27;SECRETX&#x27;}", "{&#x27;token&#x27;: [redacted]}"},
		{"&apos;secret&apos;: &apos;SECRETX&apos;", "&apos;secret&apos;: [redacted]"},
		{"%27token%27%3A%27SECRETX%27", "%27token%27%3A[redacted]"},
		{"%2522token%2522%253A%2522SECRETX%2522", "%2522token%2522%253A[redacted]"},
		{"\"token\": {\n \"value\": \"S\"\n},\n\"next\": 1", "\"token\": [redacted]\n\"next\": 1"},
		{"mysql -u root -p'EXAMPLE pw' db", "mysql -u root -p[redacted] db"},
		{"mysql -u root -p\"EXAMPLE pw\" db", "mysql -u root -p[redacted] db"},
		{"mysql -uroot -p123456 db", "mysql -uroot -p[redacted] db"},
		{"app --password \"correct horse\" --x", "app --password [redacted] --x"},
		{"app --password 'correct horse'", "app --password [redacted]"},
		{"x --client_secret SECRETX", "x --client_secret [redacted]"},
		{"x --api_key SECRETX", "x --api_key [redacted]"},
		{"x --PASSWORD SECRETX", "x --PASSWORD [redacted]"},
		{"'Authorization' => 'Bearer SECRETX'", "'Authorization' => [redacted]"},
		{"$config['api_key'] = 'SECRETX';", "$config['api_key'] = [redacted];"},
		{"\"api_key\" => \"EXAMPLE1\", 'a' => 1", "\"api_key\" => [redacted], 'a' => 1"},
		{`{"auth":"EXAMPLE1"}`, `{"auth":[redacted]}`},
		{"&quot;password&quot;: &quot;it&#39;s secret pw&quot; ok", "&quot;password&quot;: [redacted] ok"},
		{"&quot;password&quot;: &quot;it&#x27;s secret pw&quot; ok", "&quot;password&quot;: [redacted] ok"},
		{"&#39;password&#39;: &#39;say &quot;hi&quot; pw&#39; ok", "&#39;password&#39;: [redacted] ok"},
		{"token: sk-abcdefghijklmnopqrstuvwxyz.SECRETtail", "token: [redacted]"},
		{"api_key=AIzaEXAMPLE0123456789abcdefghijklmnopqr.SECRET ok", "api_key=[redacted] ok"},
		{"token: ghp_EXAMPLE0123456789abcdefghijklmnopqrstu!SECRET", "token: [redacted]"},
		{`{"token": "sk-abcdefghijklmnopqrstuvwxyz"}`, `{"token": [redacted]}`},
		{"mysql -u root -e \"SELECT 1;\" -pSECRET db", "mysql -u root -e \"SELECT 1;\" -p[redacted] db"},
		{"mysql -h 'a&b' -pSECRET db", "mysql -h 'a&b' -p[redacted] db"},
		{`"password": ["SECRET1", "SECRET2"], "a": 1`, `"password": [redacted], "a": 1`},
		{"password: [SECRET1, SECRET2\nnext", "password: [redacted]\nnext"},
		{"$headers['Authorization'] = 'Bearer SECRET';", "$headers['Authorization'] = [redacted]"},
		{`"token": ["a]b", "c"]`, `"token": [redacted]`},
		{"password: [x](https://h)", "password: [redacted])"},
		{`token: "abc"def`, "token: [redacted]"},
		{"Bearer [SECRET]tail", "Bearer [redacted]"},
		{"token: [it's a secret] ok", "token: [redacted] ok"},
		{`token: ["SECRET`, "token: [redacted]"},
		{`token: ["SECRET1", "SECRET2`, "token: [redacted]"},
		{"password: [it's, SECRET]", "password: [redacted]"},
		{`tokens: ["a", 'b, SECRET]`, "tokens: [redacted]"},
		{`token: ["abc", 'd]e'] after`, "token: [redacted] after"},
		{`token: ['x'] then ["y"]`, `token: [redacted] then ["y"]`},
		{`token: ["a]b", "S"] ok`, "token: [redacted] ok"},
		{"token: [\"a\nb\"] ok", "token: [redacted]\nb\"] ok"},
		// Readable.
		{"gh auth login --with-token < mytoken.txt", "gh auth login --with-token < mytoken.txt"},
		{"x --token | tee log", "x --token | tee log"},
		{"x --token > out.txt", "x --token > out.txt"},
		{"tokens [1, 2]", "tokens [1, 2]"},
		{"mysql -e 'SELECT 1' ; ssh -p2222 host", "mysql -e 'SELECT 1' ; ssh -p2222 host"},
		{"docker run -d --name mysql -p3306:3306 mysql:8", "docker run -d --name mysql -p3306:3306 mysql:8"},
		{"docker run --name mysql -p127.0.0.1:3306:3306 mysql", "docker run --name mysql -p127.0.0.1:3306:3306 mysql"},
		{"mysql -u root -p mydb; ssh -p2222 host", "mysql -u root -p mydb; ssh -p2222 host"},
		{"mysql -u root -p mydb && scp -P22 -p a b", "mysql -u root -p mydb && scp -P22 -p a b"},
		{"she said &quot;token&quot; twice", "she said &quot;token&quot; twice"},
		{"rock &apos;n&apos; roll", "rock &apos;n&apos; roll"},
		{"cache[key] = value", "cache[key] = value"},
		{"x --Tokens 5", "x --Tokens 5"},
		{`the password is incorrect.`, `the password is incorrect.`},
		{`mysql -u root -p mydb`, `mysql -u root -p mydb`},
		{`mysql -h db -P3306 -u root -p`, `mysql -h db -P3306 -u root -p`},
		{`mysql --password -u root`, `mysql --password -u root`},
		{`docker run -p8080:80 img`, `docker run -p8080:80 img`},
		{`docker login --password-stdin registry`, `docker login --password-stdin registry`},
		{`app --token-file /etc/t`, `app --token-file /etc/t`},
		{`docker build --secret id=npm,src=.npmrc .`, `docker build --secret id=npm,src=.npmrc .`},
		{`$row = ['name' => 'Jane', 'author' => 'Ann']`, `$row = ['name' => 'Jane', 'author' => 'Ann']`},
		{`http://localhost:3000?email=a@b@c`, `http://localhost:3000?email=a@b@c`},
		{`https://example.com:8080/a@b@c`, `https://example.com:8080/a@b@c`},
		{`the quotes &quot;token&quot; and &quot;secret&quot; are words`, `the quotes &quot;token&quot; and &quot;secret&quot; are words`},
		{`price%253D10`, `price%253D10`},
		{"if (a) {\n  b()\n}", "if (a) {\n  b()\n}"},
		{"\"config\": {\n  \"name\": \"x\"\n}", "\"config\": {\n  \"name\": \"x\"\n}"},
		{`--tokens 5`, `--tokens 5`},
		{"docker run -u 1000:1000 img", "docker run -u 1000:1000 img"},
		{"curl https://x\nssh -u a:b", "curl https://x\nssh -u a:b"},
		{"http://localhost:3000?email=jane@example.com", "http://localhost:3000?email=jane@example.com"},
		{"http://localhost:3000#a@b", "http://localhost:3000#a@b"},
		{"https://h:8080/p#a@b", "https://h:8080/p#a@b"},
		{"http://localhost:3000/x?email=a@b", "http://localhost:3000/x?email=a@b"},
		{"mailto:a@b.c", "mailto:a@b.c"},
		{"https://example.com/@user", "https://example.com/@user"},
		{"xoxo-hugs-and-kisses-to-all", "xoxo-hugs-and-kisses-to-all"},
		{"-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----", "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----"},
		{"-----BEGIN PGP PUBLIC KEY BLOCK-----\nX", "-----BEGIN PGP PUBLIC KEY BLOCK-----\nX"},
	} {
		got := Scrub(tc.in)
		if got != tc.want {
			t.Errorf("Scrub(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if again := Scrub(got); again != got {
			t.Errorf("Scrub(Scrub(%q)) = %q, want %q", tc.in, again, got)
		}
	}
}

func TestSecretKey(t *testing.T) {
	for key, want := range map[string]bool{
		"auth": true, "pwd": true, "pass": true, "aws_access_key_id": true, "x-auth": true, "passphrase": true, "api_key": true,
		"Authorization": true, "author": false, "passenger": false, "passport": false, "passages": false, "authored": false,
		"oauth": false, "bypass": false, "key": false, "name": false, "AccountKey": true, "X-Amz-Signature": true, "signature": false,
		"STRIPE_KEY": true, "GH_PAT": true, "sort_key": false, "idempotency_key": false, "primary_key": false, "KEY": false,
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
