// Package anthropicprov implements llm.Provider against the Anthropic Messages
// API. It is the only package in the harness that imports a model vendor SDK.
package anthropicprov

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// DefaultModel is the model used when Config.Model is empty.
const DefaultModel = "claude-opus-5"

// DefaultMaxTokens leaves the model room to finish a thought. Truncation is
// visible (llm.StopMaxTokens) rather than silent, but a truncated turn still
// costs a round trip, so the default is generous.
const DefaultMaxTokens = 16000

// Config configures the provider.
type Config struct {
	// APIKey is optional: when empty the SDK resolves credentials itself
	// (ANTHROPIC_API_KEY, then ANTHROPIC_AUTH_TOKEN, then an `ant auth login`
	// profile), so a host with a configured profile needs no key here.
	APIKey string
	Model  string
	// MaxTokens caps a single turn. Request.MaxTokens overrides it per call.
	MaxTokens int
	// ContextTokens enables automatic harness compaction at this deployment's
	// actual context window. Zero leaves compaction policy to the host.
	ContextTokens int
	// Pricing is optional and used only for cache-cost telemetry estimates.
	Pricing *llm.Pricing
	// Effort tunes thinking depth and overall token spend: low, medium, high,
	// xhigh, max. Empty means the API default (high).
	Effort string
	// Timeout bounds one inference call. Zero uses the SDK default.
	Timeout time.Duration
	// BaseURL and HTTPClient are optional host-injected transport seams. They
	// are primarily useful for compatible gateways and deterministic tests.
	BaseURL    string
	HTTPClient *http.Client
}

// Provider is a concurrency-safe llm.Provider.
type Provider struct {
	client    anthropic.Client
	model     string
	maxTokens int
	effort    anthropic.OutputConfigEffort
	info      llm.ModelInfo
}

// New builds a provider.
func New(cfg Config) *Provider {
	// Disable the SDK's own retry loop so the harness loop owns retries,
	// EventRetry emission, Retry-After delays, and per-attempt InferenceTrace
	// telemetry without multiplying attempt counts.
	opts := []option.RequestOption{option.WithMaxRetries(0)}
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	if cfg.Timeout > 0 {
		opts = append(opts, option.WithRequestTimeout(cfg.Timeout))
	}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(cfg.HTTPClient))
	}
	model := cfg.Model
	if model == "" {
		model = DefaultModel
	}
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}
	var pricing *llm.Pricing
	if cfg.Pricing != nil {
		copy := *cfg.Pricing
		pricing = &copy
	}
	return &Provider{
		client:    anthropic.NewClient(opts...),
		model:     model,
		maxTokens: maxTokens,
		effort:    anthropic.OutputConfigEffort(cfg.Effort),
		info: llm.ModelInfo{
			ContextTokens: cfg.ContextTokens, MaxOutputTokens: maxTokens,
			SupportsTools: true, SupportsReasoning: true, Pricing: pricing,
		},
	}
}

func (p *Provider) Name() string { return "anthropic/" + p.model }
func (p *Provider) ModelInfo() llm.ModelInfo {
	info := p.info
	if info.Pricing != nil {
		copy := *info.Pricing
		info.Pricing = &copy
	}
	return info
}

// Infer runs one turn to completion.
func (p *Provider) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	params, err := p.params(req)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Messages.New(ctx, params)
	if err != nil {
		return nil, classifyError(err)
	}
	return responseFromMessage(resp)
}

func (p *Provider) params(req llm.Request) (anthropic.MessageNewParams, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}

	messages, err := toAnthropicMessages(req.Messages)
	if err != nil {
		return anthropic.MessageNewParams{}, err
	}
	// Two breakpoints: the system prompt (below) covers the fixed prefix, and
	// the latest user message covers everything the conversation has
	// accumulated — so when one turn fans out into many tool round trips,
	// every round trip after the first reads the whole history from cache.
	// The previous turn's breakpoint simply stops being marked; Anthropic
	// tolerates that, matching opencode's cache policy.
	markLatestForCache(messages)

	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(p.model),
		MaxTokens: int64(maxTokens),
		Messages:  messages,
		Tools:     toAnthropicTools(req.Tools),
	}
	if req.System != "" {
		// The system prompt is stable across a session, so it is the natural
		// cache breakpoint: tools and system are rendered before messages, and
		// marking the last system block caches both.
		params.System = []anthropic.TextBlockParam{{
			Text:         req.System,
			CacheControl: anthropic.NewCacheControlEphemeralParam(),
		}}
	}
	if p.effort != "" {
		params.OutputConfig = anthropic.OutputConfigParam{Effort: p.effort}
	}

	return params, nil
}

func responseFromMessage(resp *anthropic.Message) (*llm.Response, error) {
	// Normalize InputTokens to total prompt tokens (uncached + cache_read +
	// cache_write), matching OpenAI's prompt_tokens convention so context
	// estimates, token budgets, and cache hit rates stay accurate even when
	// uncached input exceeds cached tokens.
	cacheRead := int(resp.Usage.CacheReadInputTokens)
	cacheWrite := int(resp.Usage.CacheCreationInputTokens)
	out := &llm.Response{
		StopReason: fromAnthropicStopReason(resp.StopReason),
		Usage: llm.Usage{
			InputTokens:  int(resp.Usage.InputTokens) + cacheRead + cacheWrite,
			OutputTokens: int(resp.Usage.OutputTokens),
			CacheRead:    cacheRead,
			CacheWrite:   cacheWrite,
		},
	}
	if resp.StopReason == anthropic.StopReasonRefusal {
		out.Refusal = resp.StopDetails.Explanation
	}

	msg := llm.Message{Role: llm.RoleAssistant}
	var text strings.Builder
	for _, block := range resp.Content {
		switch variant := block.AsAny().(type) {
		case anthropic.TextBlock:
			text.WriteString(variant.Text)
		case anthropic.ToolUseBlock:
			msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
				ID:    variant.ID,
				Name:  variant.Name,
				Input: json.RawMessage(variant.JSON.Input.Raw()),
			})
		}
	}
	msg.Text = text.String()
	// Thinking blocks must be echoed back unchanged on the next request, so the
	// whole turn is kept opaque rather than reassembled from the parts above.
	msg.Opaque = resp.ToParam()
	out.Message = msg

	if msg.Text == "" && len(msg.ToolCalls) == 0 && out.StopReason != llm.StopRefusal {
		return out, llm.ErrNoContent
	}
	return out, nil
}

// markLatestForCache sets a cache breakpoint on the final content block of
// the last user-authored message. Assistant messages replayed from Opaque are
// left untouched — they are the provider's own bytes.
func markLatestForCache(messages []anthropic.MessageParam) {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != anthropic.MessageParamRoleUser || len(messages[i].Content) == 0 {
			continue
		}
		block := &messages[i].Content[len(messages[i].Content)-1]
		control := anthropic.NewCacheControlEphemeralParam()
		switch {
		case block.OfText != nil:
			block.OfText.CacheControl = control
		case block.OfToolResult != nil:
			block.OfToolResult.CacheControl = control
		}
		return
	}
}

func toAnthropicTools(tools []llm.ToolDef) []anthropic.ToolUnionParam {
	if len(tools) == 0 {
		return nil
	}
	out := make([]anthropic.ToolUnionParam, 0, len(tools))
	for _, t := range tools {
		schema := anthropic.ToolInputSchemaParam{}
		if len(t.Schema) > 0 {
			var raw map[string]any
			if err := json.Unmarshal(t.Schema, &raw); err == nil {
				if props, ok := raw["properties"]; ok {
					schema.Properties = props
				}
				if reqs, ok := raw["required"].([]any); ok {
					required := make([]string, 0, len(reqs))
					for _, r := range reqs {
						if s, ok := r.(string); ok {
							required = append(required, s)
						}
					}
					schema.Required = required
				}
				// Preserve full JSON Schema keywords ($defs, anyOf,
				// additionalProperties, etc.) for host-bridged schemas.
				extra := make(map[string]any)
				for k, v := range raw {
					if k == "type" || k == "properties" || k == "required" {
						continue
					}
					extra[k] = v
				}
				if len(extra) > 0 {
					schema.ExtraFields = extra
				}
			}
		}
		tool := anthropic.ToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: schema,
		}
		out = append(out, anthropic.ToolUnionParam{OfTool: &tool})
	}
	return out
}

func toAnthropicMessages(messages []llm.Message) ([]anthropic.MessageParam, error) {
	out := make([]anthropic.MessageParam, 0, len(messages))
	for i, m := range messages {
		switch m.Role {
		case llm.RoleAssistant:
			// Replay the provider's own representation when we have it, so
			// thinking blocks and exact tool-call encoding survive the round trip.
			if err := llm.ValidateAttachments(m.Role, m.Attachments); err != nil {
				return nil, fmt.Errorf("anthropicprov: assistant message %d: %w", i, err)
			}
			if param, ok := m.Opaque.(anthropic.MessageParam); ok {
				out = append(out, param)
				continue
			}
			blocks := make([]anthropic.ContentBlockParamUnion, 0, 1+len(m.ToolCalls))
			if m.Text != "" {
				blocks = append(blocks, anthropic.NewTextBlock(m.Text))
			}
			for _, tc := range m.ToolCalls {
				var input any
				if len(tc.Input) > 0 {
					_ = json.Unmarshal(tc.Input, &input)
				}
				blocks = append(blocks, anthropic.NewToolUseBlock(tc.ID, input, tc.Name))
			}
			if len(blocks) == 0 {
				return nil, fmt.Errorf("anthropicprov: assistant message %d is empty", i)
			}
			out = append(out, anthropic.NewAssistantMessage(blocks...))

		case llm.RoleUser:
			// All results for the preceding assistant turn must arrive in one
			// user message; splitting them teaches the model to stop calling
			// tools in parallel.
			blocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.ToolResults)+len(m.Attachments)+1)
			for _, tr := range m.ToolResults {
				blocks = append(blocks, anthropic.NewToolResultBlock(tr.CallID, tr.Content, tr.IsError))
			}
			if err := llm.ValidateAttachments(m.Role, m.Attachments); err != nil {
				return nil, fmt.Errorf("anthropicprov: user message %d: %w", i, err)
			}
			// Images before the text: the model reads the question last, which
			// is what the vendor's own guidance asks for on multi-image turns.
			for _, a := range m.Attachments {
				blocks = append(blocks, anthropic.NewImageBlockBase64(
					a.MediaType, base64.StdEncoding.EncodeToString(a.Data)))
			}
			if m.Text != "" {
				blocks = append(blocks, anthropic.NewTextBlock(m.Text))
			}
			if len(blocks) == 0 {
				return nil, fmt.Errorf("anthropicprov: user message %d is empty", i)
			}
			out = append(out, anthropic.NewUserMessage(blocks...))

		default:
			return nil, fmt.Errorf("anthropicprov: unknown role %q at message %d", m.Role, i)
		}
	}
	return out, nil
}

func fromAnthropicStopReason(r anthropic.StopReason) llm.StopReason {
	switch r {
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
		return llm.StopEndTurn
	case anthropic.StopReasonToolUse:
		return llm.StopToolUse
	case anthropic.StopReasonMaxTokens, anthropic.StopReasonModelContextWindowExceeded:
		return llm.StopMaxTokens
	case anthropic.StopReasonRefusal:
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}

// classifyError marks transient provider failures retryable so the loop backs
// off instead of ending a session on a 529.
func classifyError(err error) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		switch {
		// "prompt is too long" arrives as a 400; retrying replays the same
		// too-large request, so it gets its own type instead.
		case apiErr.StatusCode == 400 && strings.Contains(strings.ToLower(apiErr.Error()), "prompt is too long"),
			apiErr.StatusCode == 413:
			return llm.ContextOverflow(err)
		case apiErr.StatusCode == 408, apiErr.StatusCode == 409, apiErr.StatusCode == 429,
			apiErr.StatusCode >= 500:
			if apiErr.Response != nil {
				if after, ok := retryAfter(apiErr.Response.Header.Get("Retry-After")); ok {
					return llm.RetryableAfter(err, after)
				}
			}
			return llm.Retryable(err)
		default:
			return err
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// Connection-level failures reach here untyped; treat them as transient.
	return llm.Retryable(err)
}

func retryAfter(header string) (time.Duration, bool) {
	if header == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second, true
	}
	if at, err := http.ParseTime(header); err == nil {
		if d := time.Until(at); d > 0 {
			return d, true
		}
	}
	return 0, false
}
