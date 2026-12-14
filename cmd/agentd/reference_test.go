package main

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"agentd/internal/app"
	"agentd/internal/chat"
	"agentd/internal/testutil"
	"agentd/internal/tools"
	"agentd/internal/tools/gmail"
	"agentd/internal/tools/portfolio"
	"agentd/internal/tools/web"
)

// TestReferenceMatchesTheCLI keeps the chat's reference honest: it may only name commands
// and tools that exist, and it must cover every connection the short help lists.
func TestReferenceMatchesTheCLI(t *testing.T) {
	cli := help + usage

	for _, m := range regexp.MustCompile("`agentd ([a-z]+)(?: ([a-z]+))?[^`]*`").FindAllStringSubmatch(chat.Reference, -1) {
		name, sub := m[1], m[2]
		if !knownCommand(name) {
			t.Errorf("reference names %s, but %q is not a command", m[0], name)
			continue
		}
		if sub != "" && !slices.ContainsFunc(strings.Split(cli, "\n"), func(line string) bool {
			return strings.Contains(line, name+" ") && slices.Contains(strings.FieldsFunc(line, notWordRune), sub)
		}) {
			t.Errorf("reference names %s, but no help or usage line shows %q %q", m[0], name, sub)
		}
	}

	a := app.New(testutil.Open(t, testutil.DBPath(t)), nil, "", tools.Registry{}, time.Now)
	exists := map[string]bool{}
	for name := range a.Gateway.Tools {
		exists[name] = true
	}
	optional := append([]tools.Tool{&web.Reader{}, &portfolio.Tool{}}, (&gmail.Account{}).Tools()...)
	for _, tool := range optional {
		exists[tool.Definition().Name] = true
	}
	for _, m := range regexp.MustCompile("`([a-z]+(?:_[a-z]+)+)`").FindAllStringSubmatch(chat.Reference, -1) {
		if !exists[m[1]] {
			t.Errorf("reference names tool %s, which does not exist", m[0])
		}
	}

	connections := strings.SplitN(help, "\nConnections\n", 2)
	if len(connections) != 2 {
		t.Fatal("the short help has no Connections section")
	}
	block, _, _ := strings.Cut(connections[1], "\n\n")
	block, _, _ = strings.Cut(block, "agentd help")
	var found []string
	for _, m := range regexp.MustCompile(`(?:agentd |\| )([a-z]+(?: [a-z]+)?)`).FindAllStringSubmatch(block, -1) {
		found = append(found, m[1])
		if !strings.Contains(chat.Reference, "`agentd "+m[1]) {
			t.Errorf("the short help lists `agentd %s` under Connections, but the reference does not", m[1])
		}
	}
	if len(found) < 4 {
		t.Fatalf("read only %q from the Connections section:\n%s", found, block)
	}
}

func notWordRune(r rune) bool { return (r < 'a' || r > 'z') && r != '-' }
