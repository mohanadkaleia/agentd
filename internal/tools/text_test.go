package tools

import "testing"

func TestFlatAndBreaksLine(t *testing.T) {
	cases := []struct {
		in     string
		flat   string
		breaks bool
	}{
		{"a\nb", "a b", true},
		{"a b", "a b", false},
		{"a\r\n\tb", "a b", true},
		{"a\u2028b", "a b", true},
		{"a\u202eb", "a b", true},
		{"a\u2067b", "a b", true},
		{"caf\u00e9", "caf\u00e9", false},
		{"\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", false},
		{"\U0001f468\u200d\U0001f469\u200d\U0001f467", "\U0001f468\u200d\U0001f469\u200d\U0001f467", false},
	}
	for _, c := range cases {
		if got := Flat(c.in); got != c.flat {
			t.Errorf("Flat(%q) = %q, want %q", c.in, got, c.flat)
		}
		if got := BreaksLine(c.in); got != c.breaks {
			t.Errorf("BreaksLine(%q) = %v, want %v", c.in, got, c.breaks)
		}
	}
}
