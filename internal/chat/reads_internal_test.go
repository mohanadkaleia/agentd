package chat

import (
	"strings"
	"testing"
)

// A name/value pair hides its value when the name looks like a secret, whatever the case
// of its field names, and keeps it when it does not.
func TestRedactTextHidesTheValueOfASecretName(t *testing.T) {
	for _, in := range []string{
		`{"Parameter":{"Name":"/prod/db/password","Value":"SECRET1"}}`,
		`{"name":"Authorization","values":["SECRET2"]}`,
		`{"Key":"X-Api-Key","Value":"SECRET3"}`,
		`{"name":"STRIPE_KEY","value":"SECRET4"}`,
		`{"env":{"GH_PAT":"SECRET5"}}`,
	} {
		if got := redactText(in); strings.Contains(got, "SECRET") || !strings.Contains(got, "[redacted]") {
			t.Errorf("redactText(%s) = %s, want the value redacted", in, got)
		}
	}
	for _, in := range []string{
		`{"Name":"Subject","Value":"Refund"}`,
		`{"name":"sort_key","value":"date"}`,
		`{"name":"idempotency_key","value":"abc"}`,
		`{"name":"primary_key","value":"id"}`,
	} {
		if got := redactText(in); got != in {
			t.Errorf("redactText(%s) = %s, want it unchanged", in, got)
		}
	}
}
