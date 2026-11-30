package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestFailPrintsErrorsWithoutTerminalEscapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
		want string
	}{
		{
			name: "wrapped server text",
			err:  fmt.Errorf("connect fake: %w", errors.New("bad\x1b[31m red\x1b]0;t\x07\nsecond\u202Eline")),
			code: 1,
			want: "agentd: connect fake: bad red\nsecondline\n",
		},
		{name: "exit status with a message", err: &exitError{code: 3, msg: "a\x1bb"}, code: 3, want: "agentd: a\n"},
		{name: "silent exit status", err: &exitError{code: 2}, code: 2, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			if code := fail(&b, tc.err); code != tc.code {
				t.Fatalf("exit status = %d, want %d", code, tc.code)
			}
			if b.String() != tc.want {
				t.Fatalf("printed %q, want %q", b.String(), tc.want)
			}
		})
	}
}
