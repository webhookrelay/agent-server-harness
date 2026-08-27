// Package llm is the harness's provider-neutral inference boundary. Nothing
// above it imports a vendor SDK, so swapping or adding a provider is a package
// under here plus one line of wiring.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Role is the author of a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is one turn of the conversation. A turn carries text, tool calls the
// assistant made, and results for tool calls the assistant made previously —
// providers differ on how those are framed on the wire, and that difference
// stays inside the provider package.
type Message struct {
	Role        Role
	Text        string
	ToolCalls   []ToolCall
	ToolResults []ToolResult
	// Opaque carries provider-specific blocks (Anthropic thinking blocks, for
	// example) that must be echoed back verbatim on the next request. The loop
	// treats it as a black box.
	Opaque any
}

// ToolCall is a request from the model to run a tool.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult answers exactly one ToolCall.
type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

// ToolDef is a tool as described to the model.
type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// StopReason is why the model stopped generating. Carrying it through is not
// optional bookkeeping: StopMaxTokens means the turn was cut off mid-emission,
// so any tool call in it may be truncated and must not be executed as if it
// were complete.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
	StopOther     StopReason = "other"
)

// Usage is token accounting for one call.
type Usage struct {
	InputTokens  int
	OutputTokens int
	CacheRead    int
	CacheWrite   int
}

func (u Usage) Total() int { return u.InputTokens + u.OutputTokens }

// Request is one inference call.
type Request struct {
	System    string
	Messages  []Message
	Tools     []ToolDef
	MaxTokens int
	// CacheKey is a stable per-conversation hint for provider prompt caches.
	// OpenAI-style servers receive it as prompt_cache_key, which routes every
	// request of one session to the same cache shard — without it, a busy or
	// load-balanced server may never see two requests land together.
	// Providers with no equivalent ignore it.
	CacheKey string
}

// Response is one completed assistant turn.
type Response struct {
	Message    Message
	StopReason StopReason
	Usage      Usage
	// Refusal carries the provider's explanation when StopReason is StopRefusal.
	Refusal string
}

// Provider performs inference. Implementations must be safe for concurrent use
// by multiple sessions.
type Provider interface {
	// Name identifies the provider and model, for logs and events.
	Name() string
	// Infer runs one turn to completion.
	Infer(ctx context.Context, req Request) (*Response, error)
}

// RetryableError marks a failure worth retrying with backoff (provider 5xx,
// rate limit, transient network). Anything not marked is terminal.
type RetryableError struct{ Err error }

func (e *RetryableError) Error() string { return e.Err.Error() }
func (e *RetryableError) Unwrap() error { return e.Err }

// Retryable wraps err as retryable.
func Retryable(err error) error { return &RetryableError{Err: err} }

// IsRetryable reports whether err was marked retryable.
func IsRetryable(err error) bool {
	var r *RetryableError
	return errors.As(err, &r)
}

// ErrNoContent is returned when a provider yields a turn with neither text nor
// tool calls, which would otherwise spin the loop.
var ErrNoContent = fmt.Errorf("llm: model returned an empty turn")
