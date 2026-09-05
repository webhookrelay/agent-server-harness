// Package llm is the harness's provider-neutral inference boundary. Nothing
// above it imports a vendor SDK, so swapping or adding a provider is a package
// under here plus one line of wiring.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	// Attachments is non-text content on a user message — a screenshot of a
	// failing delivery, a diagram of the routing the customer wants. Only user
	// messages carry them; a provider that is handed one on an assistant
	// message rejects the request rather than silently dropping it.
	Attachments []Attachment
	// Opaque carries provider-specific blocks (Anthropic thinking blocks, for
	// example) that must be echoed back verbatim on the next request. The loop
	// treats it as a black box.
	Opaque any
}

// Attachment is one piece of non-text content the host attached to a user
// message.
//
// It carries bytes, never a URL, and that is a security decision rather than a
// simplification: a URL would be fetched by the model provider, from its
// network, outside the harness's dialer and therefore outside the SSRF check
// that dialer exists to enforce. A host that has a URL fetches it through its
// own guarded path and attaches what came back.
type Attachment struct {
	// MediaType is an IANA type from the supported set — see Attachment.Validate.
	MediaType string
	// Data is the raw bytes. Providers base64 them for the wire; nothing above
	// the provider boundary should be holding an encoded string.
	Data []byte
	// Name is an optional label shown to a host and sent to no provider. It
	// exists so a client can render "invoice.png" next to the thumbnail.
	Name string
}

// Attachment limits. Images are expensive in tokens — roughly 1.5k each at
// full size — so the count cap is about the model's attention and the host's
// bill as much as it is about transport.
const (
	MaxAttachmentBytes = 5 << 20
	MaxAttachments     = 8
)

// SupportedMediaTypes is what a provider in this repository can actually put on
// the wire. The list is an allowlist rather than a pass-through because a media
// type a provider does not understand is dropped silently, and an agent that
// answers confidently about an image it never received is exactly the failure
// the harness exists to prevent.
var SupportedMediaTypes = []string{
	"image/jpeg", "image/png", "image/gif", "image/webp",
}

// ErrAttachmentRole reports an attachment on a message that cannot carry one.
var ErrAttachmentRole = errors.New("llm: only user messages may carry attachments")

// Validate reports whether this attachment can be sent as-is.
func (a Attachment) Validate() error {
	if len(a.Data) == 0 {
		return fmt.Errorf("llm: attachment %q is empty", a.Name)
	}
	if len(a.Data) > MaxAttachmentBytes {
		return fmt.Errorf("llm: attachment %q is %d bytes; the maximum is %d",
			a.Name, len(a.Data), MaxAttachmentBytes)
	}
	if !slices.Contains(SupportedMediaTypes, a.MediaType) {
		return fmt.Errorf("llm: attachment %q has media type %q; supported types are %s",
			a.Name, a.MediaType, strings.Join(SupportedMediaTypes, ", "))
	}
	return nil
}

// ValidateAttachments checks a whole set bound for one message.
func ValidateAttachments(role Role, attachments []Attachment) error {
	if len(attachments) == 0 {
		return nil
	}
	if role != RoleUser {
		return ErrAttachmentRole
	}
	if len(attachments) > MaxAttachments {
		return fmt.Errorf("llm: %d attachments; the maximum is %d", len(attachments), MaxAttachments)
	}
	for _, a := range attachments {
		if err := a.Validate(); err != nil {
			return err
		}
	}
	return nil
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

// PromptTokens is everything the model read this call, cached or not.
//
// It exists because the two providers disagree about what InputTokens means
// and the harness deliberately does not normalise it away: an OpenAI-style
// server reports prompt_tokens as the whole prompt with cached_tokens a subset
// of it, while Anthropic reports input_tokens as the part that was *not*
// served from cache. Adding the fields is right for one and double-counts for
// the other.
//
// Reads that fit inside the input count are therefore treated as a subset, and
// reads that exceed it as additional. Getting this wrong understates the hit
// rate badly — a session running at 96% displayed as 49%.
func (u Usage) PromptTokens() int { return PromptTotal(u.InputTokens, u.CacheRead, u.CacheWrite) }

// CacheHitRate is the fraction of the prompt served from cache, 0 to 1. It is
// the number worth watching: an agent loop that stops hitting the cache costs
// several times one that keeps hitting it.
func (u Usage) CacheHitRate() float64 { return HitRate(u.InputTokens, u.CacheRead, u.CacheWrite) }

// PromptTotal applies the subset-or-additional rule to raw counts, for callers
// holding stored columns rather than a Usage.
func PromptTotal(inputTokens, cacheRead, cacheWrite int) int {
	cached := cacheRead + cacheWrite
	if cached <= inputTokens {
		return inputTokens
	}
	return inputTokens + cached
}

// EffectivePromptTotal weights the prompt by what it approximately costs:
// tokens served from cache count at one tenth, everything else at full
// weight. An agent loop resends its whole context every round trip, so a raw
// prompt count grows with iterations × context size even when nearly all of
// it is cache hits; budgets and quotas that used the raw count cut off
// tool-heavy turns that had barely spent anything. The 10x discount tracks
// the cached-read pricing of both providers closely enough for budgeting.
func EffectivePromptTotal(inputTokens, cacheRead, cacheWrite int) int {
	total := PromptTotal(inputTokens, cacheRead, cacheWrite)
	if cacheRead <= 0 {
		return total
	}
	if cacheRead > total {
		// Malformed counts; discount everything rather than going negative.
		cacheRead = total
	}
	return total - cacheRead + cacheRead/10
}

// HitRate applies the same rule. Zero reads is zero, never a division by zero.
func HitRate(inputTokens, cacheRead, cacheWrite int) float64 {
	if cacheRead <= 0 {
		return 0
	}
	total := PromptTotal(inputTokens, cacheRead, cacheWrite)
	if total == 0 {
		return 0
	}
	return float64(cacheRead) / float64(total)
}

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

// ModelInfo is the small, stable part of a model catalog the loop can act on.
// Values are host/provider supplied rather than guessed from a model name;
// compatible endpoints routinely reuse names for deployments with different
// limits. Zero means unknown and leaves the existing host configuration alone.
type ModelInfo struct {
	ContextTokens     int
	MaxOutputTokens   int
	SupportsTools     bool
	SupportsReasoning bool
	Pricing           *Pricing
}

// Pricing is optional USD pricing per million tokens. It is used only for
// telemetry estimates; absence never changes inference behaviour.
type Pricing struct {
	InputPerMillion      float64
	OutputPerMillion     float64
	CacheReadPerMillion  float64
	CacheWritePerMillion float64
}

// ModelInformer is an optional provider capability. The core Provider remains
// deliberately small so existing provider implementations keep working.
type ModelInformer interface {
	ModelInfo() ModelInfo
}

// Info returns provider-supplied model metadata, or zero values when the
// provider does not advertise it.
func Info(provider Provider) ModelInfo {
	if informer, ok := provider.(ModelInformer); ok {
		return informer.ModelInfo()
	}
	return ModelInfo{}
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
