// Package openaiprov implements llm.Provider against any OpenAI-compatible
// chat-completions endpoint (vLLM, llama.cpp, GLM, DeepSeek, OpenAI itself).
//
// It exists for the evaluation path: pointing the harness at a local or lab
// model without adding a vendor SDK. The wire format is small enough that
// net/http and encoding/json cover it, which keeps the dependency rule intact.
package openaiprov

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// DefaultMaxTokens mirrors anthropicprov: generous, so truncation is a visible
// stop reason rather than a common one.
const DefaultMaxTokens = 16000

// Config configures the provider.
type Config struct {
	// BaseURL is the API root, e.g. "http://100.89.187.17:8051/v1". The
	// provider appends /chat/completions.
	BaseURL string
	// APIKey is sent as a bearer token when set.
	APIKey string
	// Model is the model id, e.g. "glm-5.3-flash".
	Model string
	// MaxTokens caps a single turn. Request.MaxTokens overrides it per call.
	MaxTokens int
	// Timeout bounds one inference call. Zero means 120s: local models can be
	// slow, and the session's TurnTimeout is the real ceiling.
	Timeout time.Duration
	// ReasoningEffort is forwarded when set. Compatible servers commonly accept
	// none, low, medium or high; empty preserves the server's model default.
	ReasoningEffort string
	// ThinkingTokenBudget is a vLLM-compatible cap on reasoning tokens. Zero
	// omits it so servers without the extension keep working.
	ThinkingTokenBudget int
	// HTTPClient overrides the client, for tests. Timeout is ignored when set.
	HTTPClient *http.Client
}

// Provider is a concurrency-safe llm.Provider.
type Provider struct {
	client              *http.Client
	baseURL             string
	apiKey              string
	model               string
	maxTokens           int
	effort              string
	thinkingTokenBudget int
}

// New builds a provider.
func New(cfg Config) *Provider {
	client := cfg.HTTPClient
	if client == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 120 * time.Second
		}
		client = &http.Client{Timeout: timeout}
	}
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}
	return &Provider{
		client:              client,
		baseURL:             strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:              cfg.APIKey,
		model:               cfg.Model,
		maxTokens:           maxTokens,
		effort:              cfg.ReasoningEffort,
		thinkingTokenBudget: cfg.ThinkingTokenBudget,
	}
}

func (p *Provider) Name() string { return "openai-compat/" + p.model }

// --- wire types ---

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name string `json:"name"`
	// Arguments is a JSON object serialised as a string — that is the OpenAI
	// wire format, not a mistake.
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type wireRequest struct {
	Model     string        `json:"model"`
	Messages  []wireMessage `json:"messages"`
	Tools     []wireTool    `json:"tools,omitempty"`
	MaxTokens int           `json:"max_tokens,omitempty"`
	// Optional because not every OpenAI-compatible server implements reasoning.
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	ThinkingTokenBudget int    `json:"thinking_token_budget,omitempty"`
	// PromptCacheKey routes requests sharing a prefix to the same cache shard
	// (OpenAI; harmless where unsupported).
	PromptCacheKey string             `json:"prompt_cache_key,omitempty"`
	Stream         bool               `json:"stream,omitempty"`
	StreamOptions  *wireStreamOptions `json:"stream_options,omitempty"`
}

type wireStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireResponse struct {
	Choices []struct {
		Message struct {
			Content   string         `json:"content"`
			ToolCalls []wireToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// Infer runs one turn to completion.
func (p *Provider) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}

	wreq := wireRequest{
		Model:               p.model,
		Messages:            toWireMessages(req.System, req.Messages),
		Tools:               toWireTools(req.Tools),
		MaxTokens:           maxTokens,
		ReasoningEffort:     p.effort,
		ThinkingTokenBudget: p.thinkingTokenBudget,
		PromptCacheKey:      req.CacheKey,
	}

	body, err := json.Marshal(wreq)
	if err != nil {
		return nil, fmt.Errorf("openaiprov: encoding request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		// Connection-level failures are transient until proven otherwise.
		return nil, llm.Retryable(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, llm.Retryable(err)
	}

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("openaiprov: HTTP %d: %s", resp.StatusCode, clip(raw, 500))
		switch {
		// Overflow is checked before the retryable classes: some servers
		// return it as a 400, some as a 413, and retrying it just replays
		// the same too-large request.
		case isOverflow(resp.StatusCode, raw):
			return nil, llm.ContextOverflow(err)
		case resp.StatusCode == 408, resp.StatusCode == 409, resp.StatusCode == 429,
			resp.StatusCode >= 500:
			if after, ok := retryAfter(resp.Header.Get("Retry-After")); ok {
				return nil, llm.RetryableAfter(err, after)
			}
			return nil, llm.Retryable(err)
		default:
			return nil, err
		}
	}

	var wresp wireResponse
	if err := json.Unmarshal(raw, &wresp); err != nil {
		return nil, fmt.Errorf("openaiprov: decoding response: %w (%s)", err, clip(raw, 200))
	}
	if wresp.Error != nil {
		return nil, fmt.Errorf("openaiprov: API error: %s", wresp.Error.Message)
	}
	if len(wresp.Choices) == 0 {
		return nil, fmt.Errorf("openaiprov: response has no choices (%s)", clip(raw, 200))
	}

	choice := wresp.Choices[0]
	msg := llm.Message{Role: llm.RoleAssistant, Text: choice.Message.Content}
	for _, tc := range choice.Message.ToolCalls {
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
			ID:    tc.ID,
			Name:  tc.Function.Name,
			Input: json.RawMessage(args),
		})
	}

	out := &llm.Response{
		Message:    msg,
		StopReason: fromFinishReason(choice.FinishReason, len(msg.ToolCalls) > 0),
		Usage: llm.Usage{
			InputTokens:  wresp.Usage.PromptTokens,
			OutputTokens: wresp.Usage.CompletionTokens,
			CacheRead:    wresp.Usage.PromptTokensDetails.CachedTokens,
		},
	}

	if msg.Text == "" && len(msg.ToolCalls) == 0 {
		return out, llm.ErrNoContent
	}
	return out, nil
}

// toWireMessages flattens the harness's message shape into OpenAI roles. The
// asymmetry with the Anthropic provider is deliberate: there, tool results are
// blocks inside a user message; here each result is its own "tool" message.
func toWireMessages(system string, messages []llm.Message) []wireMessage {
	out := make([]wireMessage, 0, len(messages)+1)
	if system != "" {
		out = append(out, wireMessage{Role: "system", Content: system})
	}
	for _, m := range messages {
		switch m.Role {
		case llm.RoleAssistant:
			wm := wireMessage{Role: "assistant", Content: m.Text}
			for _, tc := range m.ToolCalls {
				wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: wireFunction{
						Name:      tc.Name,
						Arguments: string(tc.Input),
					},
				})
			}
			out = append(out, wm)
		case llm.RoleUser:
			for _, tr := range m.ToolResults {
				out = append(out, wireMessage{
					Role:       "tool",
					ToolCallID: tr.CallID,
					Content:    tr.Content,
				})
			}
			if m.Text != "" {
				out = append(out, wireMessage{Role: "user", Content: m.Text})
			}
		}
	}
	return out
}

func toWireTools(tools []llm.ToolDef) []wireTool {
	out := make([]wireTool, 0, len(tools))
	for _, t := range tools {
		var wt wireTool
		wt.Type = "function"
		wt.Function.Name = t.Name
		wt.Function.Description = t.Description
		wt.Function.Parameters = t.Schema
		if len(wt.Function.Parameters) == 0 {
			wt.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, wt)
	}
	return out
}

func fromFinishReason(reason string, hasToolCalls bool) llm.StopReason {
	// Some servers report "stop" even when the turn carries tool calls; the
	// calls are what matters, so they win over the label.
	if hasToolCalls {
		return llm.StopToolUse
	}
	switch reason {
	case "stop":
		return llm.StopEndTurn
	case "tool_calls", "function_call":
		return llm.StopToolUse
	case "length":
		return llm.StopMaxTokens
	case "content_filter":
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}

// overflowMarkers are the phrasings OpenAI-compatible servers use for a
// request that no longer fits the model's window.
var overflowMarkers = []string{
	"context_length_exceeded",
	"maximum context length",
	"context length",
	"context window",
	"input is too long",
}

func isOverflow(status int, body []byte) bool {
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(string(body))
	for _, marker := range overflowMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// retryAfter parses a Retry-After header: delta seconds or an HTTP date.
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

func clip(b []byte, n int) string {
	s := string(b)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
