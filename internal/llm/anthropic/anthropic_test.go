package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/option"

	"agentd/internal/llm"
)

const toolTurn = `{
  "id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
  "content": [
    {"type": "thinking", "thinking": "", "signature": "sig-abc"},
    {"type": "text", "text": "Checking both."},
    {"type": "tool_use", "id": "toolu_1", "name": "web_search", "input": {"query": "refund"}},
    {"type": "tool_use", "id": "toolu_2", "name": "web_search", "input": {"query": "claims"}}
  ],
  "stop_reason": "tool_use", "stop_sequence": null,
  "usage": {"input_tokens": 120, "output_tokens": 40}
}`

const finalTurn = `{
  "id": "msg_2", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
  "content": [{"type": "text", "text": "Done."}],
  "stop_reason": "end_turn", "stop_sequence": null,
  "usage": {"input_tokens": 200, "output_tokens": 5}
}`

type fakeAPI struct {
	replies  []string
	requests []map[string]any
	headers  []http.Header
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.requests = append(f.requests, req)
	f.headers = append(f.headers, r.Header.Clone())
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, f.replies[0]) // a failed write surfaces as an error in the client under test
	f.replies = f.replies[1:]
}

func newTestProvider(t *testing.T, api *fakeAPI) *Provider {
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return New(Config{Options: []option.RequestOption{
		option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0),
	}})
}

func TestRoundTripPreservesNativeBlocksAndMergesToolResults(t *testing.T) {
	api := &fakeAPI{replies: []string{toolTurn, finalTurn}}
	p := newTestProvider(t, api)
	ctx := context.Background()
	tools := []llm.ToolDefinition{{
		Name: "web_search", Description: "search",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
	}}
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "be careful"},
		{Role: llm.RoleUser, Content: "get my refund"},
	}

	first, err := p.Complete(ctx, llm.Request{Messages: msgs, Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	if first.StopReason != llm.StopToolUse || len(first.Message.ToolCalls) != 2 {
		t.Fatalf("first response = %+v", first)
	}
	if got := string(first.Message.ToolCalls[0].Arguments); got != `{"query": "refund"}` && got != `{"query":"refund"}` {
		t.Fatalf("tool arguments = %s", got)
	}
	if first.Usage.InputTokens != 120 || first.Usage.CostMicros != 1280 || first.Model != DefaultModel {
		t.Fatalf("usage = %+v", first.Usage)
	}

	persisted, _ := json.Marshal(first.Message)
	var restored llm.Message
	if err := json.Unmarshal(persisted, &restored); err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs, restored,
		llm.Message{Role: llm.RoleTool, ToolCallID: "toolu_1", Content: `{"results":["a"]}`},
		llm.Message{Role: llm.RoleTool, ToolCallID: "toolu_2", Content: `{"error":"denied"}`},
	)
	second, err := p.Complete(ctx, llm.Request{Messages: msgs, Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	if second.StopReason != llm.StopEnd || second.Message.Content != "Done." {
		t.Fatalf("second response = %+v", second)
	}

	req := api.requests[1]
	if req["model"] != DefaultModel || req["fallbacks"] != "default" {
		t.Fatalf("model=%v fallbacks=%v", req["model"], req["fallbacks"])
	}
	if !strings.Contains(api.headers[1].Get("anthropic-beta"), "server-side-fallback-2026-07-01") {
		t.Fatalf("beta header = %q", api.headers[1].Get("anthropic-beta"))
	}
	system := req["system"].([]any)
	if system[0].(map[string]any)["text"] != "be careful" {
		t.Fatalf("system = %v", system)
	}
	messages := req["messages"].([]any)
	if len(messages) != 3 {
		t.Fatalf("messages = %d, want user/assistant/user", len(messages))
	}
	assistant := messages[1].(map[string]any)["content"].([]any)
	if b := assistant[0].(map[string]any); b["type"] != "thinking" || b["signature"] != "sig-abc" {
		t.Fatalf("thinking block not replayed verbatim: %v", b)
	}
	results := messages[2].(map[string]any)["content"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["type"] != "tool_result" {
		t.Fatalf("tool results not merged into one user turn: %v", results)
	}
}

func TestForeignAssistantMessagesAreRebuilt(t *testing.T) {
	_, msgs, err := toMessages([]llm.Message{
		{Role: llm.RoleUser, Content: "hi"},
		{Role: llm.RoleAssistant, Native: &llm.Native{Provider: "ollama", Payload: json.RawMessage(`{}`)},
			ToolCalls: []llm.ToolCall{{ID: "c1", Name: "web_search", Arguments: json.RawMessage(`"not an object"`)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(msgs[1])
	if !strings.Contains(string(body), `"tool_use"`) || !strings.Contains(string(body), `"invalid_arguments":"not an object"`) {
		t.Fatalf("rebuilt assistant = %s", body)
	}
}

func TestRefusalMapsToNeutralStop(t *testing.T) {
	api := &fakeAPI{replies: []string{`{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5",
		"content":[],"stop_reason":"refusal","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":0}}`}}
	resp, err := newTestProvider(t, api).Complete(context.Background(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != llm.StopRefusal {
		t.Fatalf("stop = %s, want refusal", resp.StopReason)
	}
}

// The request shape below is checked against a fake server only; it has never been sent
// to the real API.
func TestToolHistoryWithoutToolsSendsAPlaceholderAndToolChoiceNone(t *testing.T) {
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "get my refund"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "toolu_1", Name: "web_search", Arguments: json.RawMessage(`{"query":"refund"}`)}}},
		{Role: llm.RoleTool, ToolCallID: "toolu_1", Content: `{"results":["a"]}`},
		{Role: llm.RoleUser, Content: "why that search?"},
	}
	search := []llm.ToolDefinition{{Name: "web_search", Description: "search", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	cases := []struct {
		name        string
		req         llm.Request
		placeholder bool
	}{
		{"tool history and no tools", llm.Request{Messages: history}, true},
		{"tool history with tools", llm.Request{Messages: history, Tools: search}, false},
		{"no tool history and no tools", llm.Request{Messages: history[:1]}, false},
		{"no tool history with tools", llm.Request{Messages: history[:1], Tools: search}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			api := &fakeAPI{replies: []string{finalTurn}}
			resp, err := newTestProvider(t, api).Complete(context.Background(), c.req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StopReason != llm.StopEnd || resp.Message.Content != "Done." {
				t.Fatalf("response = %+v", resp)
			}
			req := api.requests[0]
			sent, _ := req["tools"].([]any)
			choice, hasChoice := req["tool_choice"]
			if !c.placeholder {
				if hasChoice || len(sent) != len(c.req.Tools) {
					t.Fatalf("tools = %v, tool_choice = %v; want the request unchanged", sent, choice)
				}
				return
			}
			if len(sent) != 1 || sent[0].(map[string]any)["name"] != noTools.Name {
				t.Fatalf("tools = %v, want only the placeholder", sent)
			}
			if kind, _ := choice.(map[string]any)["type"].(string); kind != "none" {
				t.Fatalf("tool_choice = %v, want none", choice)
			}
			if len(req["messages"].([]any)) != 3 {
				t.Fatalf("messages = %v, want the history unchanged", req["messages"])
			}
		})
	}
}
