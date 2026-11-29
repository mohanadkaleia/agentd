package api

import (
	"testing"
	"time"
)

func TestLoginCodeExpires(t *testing.T) {
	start := time.Now()
	cases := []struct {
		name  string
		code  func(s *sessions) string
		at    time.Duration
		works bool
	}{
		{"within the minute", func(s *sessions) string { return s.mintCode(start) }, 59 * time.Second, true},
		{"after the minute", func(s *sessions) string { return s.mintCode(start) }, 61 * time.Second, false},
		{"unknown", func(s *sessions) string { s.mintCode(start); return randomHex(32) }, 0, false},
		{"empty", func(s *sessions) string { s.mintCode(start); return "" }, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &sessions{}
			code := tc.code(s)
			if got := s.takeCode(code, start.Add(tc.at)); got != tc.works {
				t.Fatalf("first take = %v, want %v", got, tc.works)
			}
			if s.takeCode(code, start.Add(tc.at)) {
				t.Fatal("a code worked twice")
			}
		})
	}
}

func TestLoginCodesStayBounded(t *testing.T) {
	s := &sessions{}
	start := time.Now()
	first := s.mintCode(start)
	var last string
	for i := range 3 * maxSessions {
		last = s.mintCode(start.Add(time.Duration(i+1) * time.Millisecond))
	}
	if len(s.codes) > maxSessions {
		t.Fatalf("%d codes kept, cap %d", len(s.codes), maxSessions)
	}
	if s.takeCode(first, start) {
		t.Fatal("the oldest code survived the cap")
	}
	if !s.takeCode(last, start) {
		t.Fatal("the newest code was dropped")
	}
}
