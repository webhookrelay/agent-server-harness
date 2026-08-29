// Package llm is the harness's provider-neutral inference boundary. Nothing
// above it imports a vendor SDK, so swapping or adding a provider is a package
// under here plus one line of wiring.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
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
	// CacheKey is a stable common-prefix hint for provider prompt caches.
	// OpenAI-style servers receive it as prompt_cache_key, which groups requests
	// sharing system instructions and tools instead of fragmenting them by
	// conversation. Session fills it automatically; direct provider callers may
	// set it themselves.
	// Providers with no equivalent ignore it.
	CacheKey string
}

// Response is one completed assistant turn.
type Response struct {
	Message    Message
	StopReason StopReason
	Usage      Usage
	// Timing carries measurements only the provider can observe. Total call
	// latency is measured by the harness; a streaming provider fills TTFT when
	// it sees the first generated text, reasoning, or tool-call token.
	Timing Timing
	// Refusal carries the provider's explanation when StopReason is StopRefusal.
	Refusal string
}

// Timing is optional provider-side response timing. HasTTFT distinguishes a
// real zero from a non-streaming response where time to first token cannot be
// observed.
type Timing struct {
	TTFT    time.Duration
	HasTTFT bool
}

// Provider performs inference. Implementations must be safe for concurrent use
// by multiple sessions.
type Provider interface {
	// Name identifies the provider and model, for logs and events.
	Name() string
	// Infer runs one turn to completion.
	Infer(ctx context.Context, req Request) (*Response, error)
}

// Streamer is an optional Provider capability: deliver text as it generates,
// then return the same complete Response Infer would have. The loop's
// behaviour does not change — tool calls still run only from the finished
// turn — streaming exists so a person watching sees words, not a spinner.
//
// onDelta is called from the request goroutine, in order, with raw text
// fragments. If the call fails and is retried, fragments already delivered
// are void; consumers reset partial text when they see a retry.
type Streamer interface {
	Provider
	InferStream(ctx context.Context, req Request, onDelta func(text string)) (*Response, error)
}

// RetryableError marks a failure worth retrying with backoff (provider 5xx,
// rate limit, transient network). Anything not marked is terminal. After,
// when set, is the server's own requested delay (a Retry-After header) — the
// one backoff hint better than any guess.
type RetryableError struct {
	Err   error
	After time.Duration
}

func (e *RetryableError) Error() string { return e.Err.Error() }
func (e *RetryableError) Unwrap() error { return e.Err }

// Retryable wraps err as retryable.
func Retryable(err error) error { return &RetryableError{Err: err} }

// RetryableAfter wraps err as retryable with a server-requested delay.
func RetryableAfter(err error, after time.Duration) error {
	return &RetryableError{Err: err, After: after}
}

// IsRetryable reports whether err was marked retryable.
func IsRetryable(err error) bool {
	var r *RetryableError
	return errors.As(err, &r)
}

// RetryDelay reports the server-requested delay on a retryable error, if any.
func RetryDelay(err error) (time.Duration, bool) {
	var r *RetryableError
	if errors.As(err, &r) && r.After > 0 {
		return r.After, true
	}
	return 0, false
}

// ErrNoContent is returned when a provider yields a turn with neither text nor
// tool calls, which would otherwise spin the loop.
var ErrNoContent = fmt.Errorf("llm: model returned an empty turn")

// ContextOverflowError means the conversation no longer fits the model's
// window. It is its own type because it demands its own response: never a
// retry (the same bytes will overflow the same way), always compaction or an
// honest stop.
type ContextOverflowError struct{ Err error }

func (e *ContextOverflowError) Error() string { return e.Err.Error() }
func (e *ContextOverflowError) Unwrap() error { return e.Err }

// ContextOverflow wraps err as a context overflow.
func ContextOverflow(err error) error { return &ContextOverflowError{Err: err} }

// IsContextOverflow reports whether err is a context overflow.
func IsContextOverflow(err error) bool {
	var c *ContextOverflowError
	return errors.As(err, &c)
}
