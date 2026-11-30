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
	} {
		if got := redactText(in); strings.Contains(got, "SECRET") || !strings.Contains(got, "[redacted]") {
			t.Errorf("redactText(%s) = %s, want the value redacted", in, got)
		}
	}
	if in, got := `{"Name":"Subject","Value":"Refund"}`, redactText(`{"Name":"Subject","Value":"Refund"}`); got != in {
		t.Errorf("redactText(%s) = %s, want it unchanged", in, got)
	}
}
