package llm

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestNotBilledKeepsTheErrorAndMarksIt(t *testing.T) {
	cause := fmt.Errorf("anthropic: %w", context.Canceled)
	err := NotBilled(cause)
	if err.Error() != cause.Error() {
		t.Fatalf("text = %q, want %q", err, cause)
	}
	if !errors.Is(err, ErrNotBilled) || !errors.Is(err, context.Canceled) {
		t.Fatalf("errors.Is lost a match: %v", err)
	}
	if wrapped := fmt.Errorf("model: %w", err); !errors.Is(wrapped, ErrNotBilled) {
		t.Fatal("a wrapped NotBilled error no longer matches ErrNotBilled")
	}
	if errors.Is(cause, ErrNotBilled) {
		t.Fatal("an unmarked error matches ErrNotBilled")
	}
	if NotBilled(nil) != nil {
		t.Fatal("NotBilled(nil) is not nil")
	}
}
