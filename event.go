package harness

import (
	"encoding/json"
	"time"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// EventType classifies what happened. The set is deliberately small: a host
// forwarding these as SSE should be able to render every one of them without a
// lookup table.
type EventType string

const (
	// EventText is assistant prose for the user.
	EventText EventType = "text"
	// EventTextDelta is a streamed fragment of the assistant prose currently
	// being generated. The complete text still arrives as one EventText when
	// the model turn finishes, so a host may ignore deltas entirely. A host
	// that renders them discards accumulated fragments on EventRetry — a
	// retried call starts its text over.
	EventTextDelta EventType = "text_delta"
	// EventToolCall announces a tool the agent is about to run.
	EventToolCall EventType = "tool_call"
	// EventToolResult reports how that call went.
	EventToolResult EventType = "tool_result"
	// EventRefused reports a call the session's grant did not cover. Distinct
	// from a tool error: the agent asked for something it is not allowed to do.
	// The event carries the exact access that was missing, so a host can offer
	// the user a precise approval and call Session.Widen on yes.
	EventRefused EventType = "refused"
	// EventApprovalRequested reports that a tool call is paused waiting for a
	// human to allow it: the host's AskCall guard is asking. Tool, CallID and
	// Input name the call (the same CallID as its EventToolCall), Needs the
	// access it lacks, Deadline when the host will give up waiting. The
	// harness never emits it; a host publishes it into its own event stream
	// from inside the guard, alongside the session's events.
	EventApprovalRequested EventType = "approval_requested"
	// EventApprovalResolved follows with the decision: Approved, Remember
	// (the approval was also recorded for the rest of the conversation) and
	// Text (the human's reason or the host's, e.g. "no answer in time"). An
	// approved call then runs and reports EventToolResult as usual; a denied
	// one reports EventRefused.
	EventApprovalResolved EventType = "approval_resolved"
	// EventQuestionAsked reports that a tool call is paused on a question for
	// the human — the tools/ask tool, or any host tool that elicits an answer
	// mid-turn. CallID names the call (the same CallID as its EventToolCall),
	// Deadline when the host stops waiting, and Detail the question itself in
	// the host's shape. Like the approval events, the harness never emits it:
	// the host publishes it from inside the tool, alongside session events.
	EventQuestionAsked EventType = "question_asked"
	// EventQuestionAnswered follows with the outcome: Detail carries the
	// answer (or that nobody answered), Text the line the model was given.
	EventQuestionAnswered EventType = "question_answered"
	// EventUsage reports cumulative token spend for the turn.
	EventUsage EventType = "usage"
	// EventCompaction reports that older history was folded into a summary
	// (carried in Text). The conversation continues; nothing was lost that
	// the summary does not carry.
	EventCompaction EventType = "compaction"
	// EventRetry reports a transient provider failure being retried. The turn
	// is still alive; a host showing "thinking…" wants to show "retrying…"
	// instead of nothing.
	EventRetry EventType = "retry"
	// EventError is a failure that ended the turn.
	EventError EventType = "error"
	// EventChildStart announces a sub-agent session that has begun inside a
	// tool call. Child names it, Text carries its assignment, and CallID is the
	// parent tool call that spawned it — the correlation a host needs to nest
	// the child under a tool call it has already rendered. The host can stop
	// this one child with Session.CancelChild without ending the turn.
	EventChildStart EventType = "child_start"
	// EventChildDone reports a sub-agent session that ended, with its stop
	// cause and token totals — including cache reads and writes. A child's end
	// never arrives as EventDone, which always means the parent turn finished.
	EventChildDone EventType = "child_done"
	// EventDone marks the end of a turn; the session stays open for the next.
	EventDone EventType = "done"
)

// Event is one item on a session's output stream.
type Event struct {
	Type EventType `json:"type"`
	At   time.Time `json:"at"`
	// TurnID correlates every event emitted for one admitted user turn.
	TurnID string `json:"turn_id,omitempty"`
	// RequestID identifies the logical provider request; retries share it.
	RequestID string `json:"request_id,omitempty"`
	// CallID is the provider's tool-call id for tool events.
	CallID string `json:"call_id,omitempty"`

	// Text carries prose for EventText, a message for EventError/EventDenied.
	Text string `json:"text,omitempty"`

	// Tool is the tool name for EventToolCall/EventToolResult/EventRefused.
	Tool string `json:"tool,omitempty"`
	// Needs is the scope that was missing on EventRefused, e.g. "routing:change".
	Needs string `json:"needs,omitempty"`
	// Input is the tool arguments for EventToolCall.
	Input json.RawMessage `json:"input,omitempty"`
	// Summary is a short human-facing description of a tool result.
	Summary string `json:"summary,omitempty"`
	// IsError marks a failed tool result.
	IsError bool `json:"is_error,omitempty"`

	// Approved and Remember carry the decision on EventApprovalResolved.
	Approved bool `json:"approved,omitempty"`
	Remember bool `json:"remember,omitempty"`
	// Deadline is when the host stops waiting, on EventApprovalRequested and
	// EventQuestionAsked.
	Deadline time.Time `json:"deadline,omitempty"`
	// Detail is a host-defined JSON payload on the events a host publishes
	// itself: what a paused call would affect on EventApprovalRequested, the
	// question and its answer on the question events. The harness never reads
	// or sets it; it exists so a host's own payload survives every hop that
	// carries an Event (an SSE frame, a fan-out between replicas) without the
	// host inventing a second envelope.
	Detail json.RawMessage `json:"detail,omitempty"`

	// Iteration is the loop pass that produced this event, from 1.
	Iteration int `json:"iteration,omitempty"`
	// Attempt is the retry attempt for EventRetry, from 1.
	Attempt int `json:"attempt,omitempty"`
	// Usage is populated on EventUsage and EventDone.
	Usage *UsageTotals `json:"usage,omitempty"`
	// Reason explains an EventDone that was not a clean finish.
	Reason StopCause `json:"reason,omitempty"`

	// Child is the sub-agent session that produced this event. Any event
	// carrying it describes work happening inside a tool call, not the parent
	// turn: a host that ignores the field will attribute a child's tool calls
	// to its parent. Session.CancelChild takes this value.
	Child string `json:"child,omitempty"`
}

// PromptTokens is everything the model read across the turn, cached or not,
// and CacheHitRate the fraction of it served from cache. Both defer to
// llm.PromptTotal, which owns the one tricky part: the two providers disagree
// about whether InputTokens already includes the cached tokens.
func (u UsageTotals) PromptTokens() int {
	return llm.PromptTotal(u.InputTokens, u.CacheRead, u.CacheWrite)
}

func (u UsageTotals) CacheHitRate() float64 {
	return llm.HitRate(u.InputTokens, u.CacheRead, u.CacheWrite)
}

// EffectivePromptTokens is the prompt weighted by what it costs: cache reads
// at one tenth, the rest at full weight (llm.EffectivePromptTotal).
func (u UsageTotals) EffectivePromptTokens() int {
	return llm.EffectivePromptTotal(u.InputTokens, u.CacheRead, u.CacheWrite)
}

// EffectiveTokens is the turn's cost-weighted total — effective prompt plus
// output. This is the number Budget.MaxTokens meters and the one a host
// should charge against a quota; PromptTokens remains the raw context volume
// for telemetry.
func (u UsageTotals) EffectiveTokens() int {
	return u.EffectivePromptTokens() + u.OutputTokens
}

// UsageTotals is cumulative spend for a turn.
type UsageTotals struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	CacheRead    int `json:"cache_read_tokens,omitempty"`
	CacheWrite   int `json:"cache_write_tokens,omitempty"`
	Iterations   int `json:"iterations"`
	ToolCalls    int `json:"tool_calls"`
	Compactions  int `json:"compactions,omitempty"`
	// ModelCalls counts provider attempts, including failed attempts that are
	// retried. The duration fields are sums so stores can aggregate them without
	// averaging averages.
	ModelCalls          int     `json:"model_calls,omitempty"`
	ModelFailures       int     `json:"model_failures,omitempty"`
	ModelLatencyMs      int64   `json:"model_latency_ms,omitempty"`
	TTFTSamples         int     `json:"ttft_samples,omitempty"`
	TTFTTotalMs         int64   `json:"ttft_total_ms,omitempty"`
	GenerationMs        int64   `json:"generation_ms,omitempty"`
	TimedOutputTokens   int     `json:"timed_output_tokens,omitempty"`
	ExpectedCacheTokens int     `json:"expected_cache_tokens,omitempty"`
	CacheMissTokens     int     `json:"cache_miss_tokens,omitempty"`
	CacheMissCostUSD    float64 `json:"cache_miss_cost_usd,omitempty"`
}

// AverageModelLatency is the mean wall-clock duration of one provider attempt.
func (u UsageTotals) AverageModelLatency() time.Duration {
	if u.ModelCalls == 0 {
		return 0
	}
	return time.Duration(u.ModelLatencyMs/int64(u.ModelCalls)) * time.Millisecond
}

// AverageTTFT returns mean time to first generated token over streamed calls.
// The boolean is false when no provider supplied TTFT.
func (u UsageTotals) AverageTTFT() (time.Duration, bool) {
	if u.TTFTSamples == 0 {
		return 0, false
	}
	return time.Duration(u.TTFTTotalMs/int64(u.TTFTSamples)) * time.Millisecond, true
}

// OutputTokensPerSecond is aggregate generation throughput over calls with a
// measured TTFT. It excludes queue/prefill time and non-streaming calls.
func (u UsageTotals) OutputTokensPerSecond() float64 {
	if u.GenerationMs <= 0 {
		return 0
	}
	return float64(u.TimedOutputTokens) / (float64(u.GenerationMs) / 1000)
}

// InferenceTrace describes one provider attempt. It contains no prompt,
// response, arguments, or error text, so a telemetry sink cannot leak customer
// content by recording it.
type InferenceTrace struct {
	At         time.Time
	Provider   string
	Attempt    int
	Failed     bool
	StopReason llm.StopReason
	Latency    time.Duration
	TTFT       time.Duration
	HasTTFT    bool
	Usage      llm.Usage
	TurnID     string
	RequestID  string
	Iteration  int
	Kind       string
	// PrefixHash identifies the content-free system-and-tools prefix.
	PrefixHash string
	// Cache attribution compares this successful request with the previous
	// successful request for the same provider and prefix.
	ExpectedCacheTokens int
	CacheMissTokens     int
	CacheMissReason     string
	IdleSincePrevious   time.Duration
	PrefixChanged       bool
	ProviderChanged     bool
	CacheMissCostUSD    float64
}

// GenerationDuration is time after the first token until the response ended.
func (t InferenceTrace) GenerationDuration() time.Duration {
	if !t.HasTTFT || t.Latency <= t.TTFT {
		return 0
	}
	return t.Latency - t.TTFT
}

// OutputTokensPerSecond reports generation throughput for this attempt.
func (t InferenceTrace) OutputTokensPerSecond() float64 {
	generation := t.GenerationDuration()
	if generation <= 0 {
		return 0
	}
	return float64(t.Usage.OutputTokens) / generation.Seconds()
}

// StopCause says why a turn ended. Anything other than StopCauseComplete means
// the agent did not finish, and the user is told so rather than handed a
// confident-sounding partial answer.
type StopCause string

const (
	StopCauseComplete     StopCause = "complete"
	StopCauseMaxIter      StopCause = "max_iterations"
	StopCauseTokenBudget  StopCause = "token_budget"
	StopCauseDeadline     StopCause = "deadline"
	StopCauseCanceled     StopCause = "canceled"
	StopCauseRefusal      StopCause = "refusal"
	StopCauseProviderFail StopCause = "provider_failure"
	StopCauseOverflow     StopCause = "context_overflow"
	StopCauseStoreFail    StopCause = "persistence_failure"
)

func (s StopCause) explain() string {
	switch s {
	case StopCauseMaxIter:
		return "I hit this session's step limit before finishing. What I completed so far stands; the rest is unfinished."
	case StopCauseTokenBudget:
		return "I ran out of the token budget for this turn before finishing. What I completed so far stands; the rest is unfinished."
	case StopCauseDeadline:
		return "I ran out of time before finishing. What I completed so far stands; the rest is unfinished."
	case StopCauseCanceled:
		return "This turn was cancelled."
	case StopCauseRefusal:
		return "I was unable to answer this request."
	case StopCauseProviderFail:
		return "The model backend failed and I could not continue."
	case StopCauseOverflow:
		return "This conversation has grown past what I can hold at once. Start a new conversation, or repeat the request with less context."
	case StopCauseStoreFail:
		return "I could not safely save my progress, so I stopped before doing more work. What was already completed may still stand."
	default:
		return ""
	}
}
