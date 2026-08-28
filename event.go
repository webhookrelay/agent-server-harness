package harness

import (
	"encoding/json"
	"time"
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
	// EventDone marks the end of a turn; the session stays open for the next.
	EventDone EventType = "done"
)

// Event is one item on a session's output stream.
type Event struct {
	Type EventType `json:"type"`
	At   time.Time `json:"at"`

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

	// Iteration is the loop pass that produced this event, from 1.
	Iteration int `json:"iteration,omitempty"`
	// Attempt is the retry attempt for EventRetry, from 1.
	Attempt int `json:"attempt,omitempty"`
	// Usage is populated on EventUsage and EventDone.
	Usage *UsageTotals `json:"usage,omitempty"`
	// Reason explains an EventDone that was not a clean finish.
	Reason StopCause `json:"reason,omitempty"`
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
