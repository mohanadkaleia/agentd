package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"

	"agentd/internal/llm"
)

const (
	ProviderName     = "anthropic"
	DefaultModel     = "claude-opus-5-5"
	defaultMaxTokens = 16000
)

type Config struct {
	APIKey    string
	Model     string
	MaxTokens int64
	Effort    string
	// Options are applied after the API key. An option.WithHTTPClient here has no effect:
	// New appends its own HTTP client last, which tells a free failure from a billed one.
	Options []option.RequestOption
}

type Provider struct {
	client sdk.Client
	cfg    Config
}

func New(cfg Config) *Provider {
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = defaultMaxTokens
	}
	var opts []option.RequestOption
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	opts = append(opts, cfg.Options...)
	opts = append(opts, option.WithHTTPClient(meteredDoer{client: defaultHTTPClient()}))
	return &Provider{client: sdk.NewClient(opts...), cfg: cfg}
}

// defaultHTTPClient is the client the SDK uses when given none: the default transport with a
// bound on the wait for response headers, so a server that never answers does not hang a call.
func defaultHTTPClient() *http.Client {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{Transport: http.DefaultTransport}
	}
	t = t.Clone()
	t.ResponseHeaderTimeout = 10 * time.Minute
	return &http.Client{Transport: t}
}

type maybeBilledKey struct{}

// meteredDoer sends each attempt of a call and records in the call's context whether the
// attempt may have been billed: any response but a 4xx, or a request that failed after it
// may have been sent. A 4xx is a rejection before the model runs, which costs nothing.
type meteredDoer struct{ client *http.Client }

func (d meteredDoer) Do(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	res, err := d.client.Do(req) //nolint:gosec // G704: the SDK builds req for its configured Anthropic base URL; no URL comes from model or tool data
	if flag, ok := req.Context().Value(maybeBilledKey{}).(*atomic.Bool); ok &&
		(err != nil || res.StatusCode < 400 || res.StatusCode >= 500) {
		flag.Store(true)
	}
	return res, err
}

// metered returns ctx carrying a flag the doer sets once an attempt of the call may have
// been billed, and a function that marks a failed call's error llm.NotBilled when none was.
func metered(ctx context.Context) (context.Context, func(error) error) {
	billed := new(atomic.Bool)
	return context.WithValue(ctx, maybeBilledKey{}, billed), func(err error) error {
		if err == nil || billed.Load() {
			return err
		}
		return llm.NotBilled(err)
	}
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	ctx, settle := metered(ctx)
	resp, err := p.complete(ctx, req)
	return resp, settle(err)
}

func (p *Provider) complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	params, err := p.params(req)
	if err != nil {
		return llm.Response{}, err
	}
	resp, err := p.client.Beta.Messages.New(ctx, params)
	if err != nil {
		return llm.Response{}, fmt.Errorf("anthropic: %w", err)
	}
	return toResponse(resp)
}

// Stream shows the reply's text as it arrives and returns the same Response as Complete,
// built from the accumulated message. Text from separate blocks is separated by a newline,
// as Complete joins them.
func (p *Provider) Stream(ctx context.Context, req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	ctx, settle := metered(ctx)
	resp, err := p.stream(ctx, req, emit)
	return resp, settle(err)
}

func (p *Provider) stream(ctx context.Context, req llm.Request, emit func(llm.Delta)) (llm.Response, error) {
	params, err := p.params(req)
	if err != nil {
		return llm.Response{}, err
	}
	stream := p.client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	var msg sdk.BetaMessage
	texts := 0
	for stream.Next() {
		event := stream.Current()
		if err := msg.Accumulate(event); err != nil {
			return llm.Response{}, fmt.Errorf("anthropic: %w", err)
		}
		switch event.Type {
		case "content_block_start":
			if event.AsContentBlockStart().ContentBlock.Type == "text" {
				if texts > 0 {
					emit(llm.Delta{Text: "\n"})
				}
				texts++
			}
		case "content_block_delta":
			if d := event.AsContentBlockDelta().Delta; d.Type == "text_delta" {
				emit(llm.Delta{Text: d.AsTextDelta().Text})
			}
		}
	}
	if err := stream.Err(); err != nil {
		return llm.Response{}, fmt.Errorf("anthropic: %w", err)
	}
	return toResponse(&msg)
}

func (p *Provider) MaxCostMicros(req llm.Request) int64 {
	modelID := req.Model
	if modelID == "" {
		modelID = p.cfg.Model
	}
	maxTokens := p.cfg.MaxTokens
	if req.MaxTokens > 0 {
		maxTokens = int64(req.MaxTokens)
	}
	body, _ := json.Marshal(struct {
		Messages []llm.Message
		Tools    []llm.ToolDefinition
	}{req.Messages, req.Tools})
	return CostMicros(modelID, int64(len(body))/2+1, maxTokens)
}

func (p *Provider) params(req llm.Request) (sdk.BetaMessageNewParams, error) {
	modelID := req.Model
	if modelID == "" {
		modelID = p.cfg.Model
	}
	maxTokens := p.cfg.MaxTokens
	if req.MaxTokens > 0 {
		maxTokens = int64(req.MaxTokens)
	}
	system, messages, err := toMessages(req.Messages)
	if err != nil {
		return sdk.BetaMessageNewParams{}, err
	}
	params := sdk.BetaMessageNewParams{
		Model:     modelID,
		MaxTokens: maxTokens,
		System:    system,
		Messages:  messages,
		Tools:     toTools(req.Tools),
		Betas:     []sdk.AnthropicBeta{sdk.AnthropicBetaServerSideFallback2026_07_01},
		Fallbacks: sdk.BetaFallbacksParamUnion{OfDefault: constant.ValueOf[constant.Default]()},
	}
	if p.cfg.Effort != "" {
		params.OutputConfig = sdk.BetaOutputConfigParam{Effort: sdk.BetaOutputConfigEffort(p.cfg.Effort)}
	}
	if len(req.Tools) == 0 && hasToolHistory(req.Messages) {
		// A read-only copy of a session replays tool calls and results but offers no tools.
		// The documentation does not say that such a history is accepted without a tools
		// parameter; what it documents for "answer without calling tools" is tool definitions
		// with tool_choice none. The real definitions are not stored, so one placeholder
		// stands in for them and tool_choice none keeps the model from calling it.
		params.Tools = toTools([]llm.ToolDefinition{noTools})
		none := sdk.NewBetaToolChoiceNoneParam()
		params.ToolChoice = sdk.BetaToolChoiceUnionParam{OfNone: &none}
	}
	return params, nil
}

var noTools = llm.ToolDefinition{Name: "no_tools_available",
	Description: "Placeholder: no tool can be called in this conversation.",
	InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}

func hasToolHistory(msgs []llm.Message) bool {
	for _, m := range msgs {
		if m.Role == llm.RoleTool || len(m.ToolCalls) > 0 {
			return true
		}
	}
	return false
}

func toTools(defs []llm.ToolDefinition) []sdk.BetaToolUnionParam {
	tools := make([]sdk.BetaToolUnionParam, 0, len(defs))
	for _, d := range defs {
		tool := sdk.BetaToolParam{
			Name:        d.Name,
			Description: sdk.String(d.Description),
			InputSchema: param.Override[sdk.BetaToolInputSchemaParam](d.InputSchema),
		}
		tools = append(tools, sdk.BetaToolUnionParam{OfTool: &tool})
	}
	return tools
}

func toMessages(msgs []llm.Message) ([]sdk.BetaTextBlockParam, []sdk.BetaMessageParam, error) {
	var system []sdk.BetaTextBlockParam
	var out []sdk.BetaMessageParam
	var pendingUser []sdk.BetaContentBlockParamUnion
	flushUser := func() {
		if len(pendingUser) > 0 {
			out = append(out, sdk.NewBetaUserMessage(pendingUser...))
			pendingUser = nil
		}
	}
	for _, m := range msgs {
		switch m.Role {
		case llm.RoleSystem:
			system = append(system, sdk.BetaTextBlockParam{Text: m.Content})
		case llm.RoleUser:
			pendingUser = append(pendingUser, sdk.NewBetaTextBlock(m.Content))
		case llm.RoleTool:
			pendingUser = append(pendingUser, sdk.NewBetaToolResultBlock(m.ToolCallID, m.Content, false))
		case llm.RoleAssistant:
			flushUser()
			if m.Native != nil && m.Native.Provider == ProviderName {
				out = append(out, param.Override[sdk.BetaMessageParam](m.Native.Payload))
				continue
			}
			var blocks []sdk.BetaContentBlockParamUnion
			if m.Content != "" {
				blocks = append(blocks, sdk.NewBetaTextBlock(m.Content))
			}
			for _, c := range m.ToolCalls {
				blocks = append(blocks, sdk.NewBetaToolUseBlock(c.ID, objectArguments(c.Arguments), c.Name))
			}
			out = append(out, sdk.BetaMessageParam{Role: sdk.BetaMessageParamRoleAssistant, Content: blocks})
		default:
			return nil, nil, fmt.Errorf("anthropic: unsupported role %q", m.Role)
		}
	}
	flushUser()
	return system, out, nil
}

func objectArguments(args json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(args))
	if strings.HasPrefix(trimmed, "{") && json.Valid(args) {
		return args
	}
	wrapped, _ := json.Marshal(map[string]json.RawMessage{"invalid_arguments": validOrString(args)})
	return wrapped
}

func validOrString(raw json.RawMessage) json.RawMessage {
	if json.Valid(raw) {
		return raw
	}
	s, _ := json.Marshal(string(raw))
	return s
}

func toResponse(resp *sdk.BetaMessage) (llm.Response, error) {
	native, err := json.Marshal(resp.ToParam())
	if err != nil {
		return llm.Response{}, err
	}
	msg := llm.Message{
		Role:   llm.RoleAssistant,
		Native: &llm.Native{Provider: ProviderName, Payload: native},
	}
	var text []string
	for _, block := range resp.Content {
		switch b := block.AsAny().(type) {
		case sdk.BetaTextBlock:
			text = append(text, b.Text)
		case sdk.BetaToolUseBlock:
			msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
				ID:        b.ID,
				Name:      b.Name,
				Arguments: json.RawMessage(b.JSON.Input.Raw()),
			})
		}
	}
	msg.Content = strings.Join(text, "\n")
	in, out := resp.Usage.InputTokens, resp.Usage.OutputTokens
	return llm.Response{
		Model:      resp.Model,
		Message:    msg,
		StopReason: stopReason(resp.StopReason, len(msg.ToolCalls) > 0),
		Usage:      llm.Usage{InputTokens: in, OutputTokens: out, CostMicros: CostMicros(resp.Model, in, out)},
	}, nil
}

func stopReason(r sdk.BetaStopReason, hasTools bool) llm.StopReason {
	switch r {
	case sdk.BetaStopReasonRefusal:
		return llm.StopRefusal
	case sdk.BetaStopReasonMaxTokens:
		return llm.StopMaxTokens
	}
	if hasTools {
		return llm.StopToolUse
	}
	return llm.StopEnd
}
