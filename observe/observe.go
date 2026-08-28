// Package observe is the operational seam around a harness: metrics a host
// can scrape and a logger a host can supply.
//
// Nothing here is specific to any tool group or backend. The package speaks
// only the harness's own vocabulary — tools, turns, refusals, tokens — through
// two small interfaces, each with a production implementation (Prometheus,
// slog) and a bridge so hosts with their own libraries plug in without the
// harness knowing.
package observe

import (
	"context"
	"time"

	harness "github.com/webhookrelay/agent-server-harness"
)

// Outcome classifies how a tool call ended. Refused is deliberately distinct
// from Failed on the dashboard for the same reason it is distinct in the kit:
// a spike in refusals means grants are too narrow or the agent is reaching,
// and neither looks like an error rate.
type Outcome string

const (
	OutcomeOK      Outcome = "ok"
	OutcomeFailed  Outcome = "failed"
	OutcomeRefused Outcome = "refused"
)

// Metrics receives harness measurements. Implementations must be safe for
// concurrent use; sessions run as goroutines.
type Metrics interface {
	// ToolCall records one completed call, refused or not.
	ToolCall(tool string, outcome Outcome, elapsed time.Duration)
	// Turn records one finished turn: why it stopped and how long it looped.
	Turn(stopCause string, iterations int, elapsed time.Duration)
	// Tokens records model token spend, including prompt-cache traffic.
	// Cache reads are the cheap tokens; a falling read count against a flat
	// input count means the prompt prefix stopped being stable — usually a
	// prompt or tool-schema change — and the same work now costs more.
	Tokens(input, output, cacheRead, cacheWrite int)
}

// InferenceMetrics is the optional provider-performance extension. It stays
// separate from Metrics so adding inference telemetry does not break hosts
// that already implement the stable tool/turn/token interface.
type InferenceMetrics interface {
	Inference(harness.InferenceTrace)
}

// NopMetrics discards everything.
func NopMetrics() Metrics { return nop{} }

type nop struct{}

func (nop) ToolCall(string, Outcome, time.Duration) {}
func (nop) Turn(string, int, time.Duration)         {}
func (nop) Tokens(int, int, int, int)               {}

// Guard reports every tool call to m. It composes like any other guard:
//
//	kit = kit.Guarded(observe.Guard(metrics))
func Guard(m Metrics) harness.Guard {
	return harness.Record(func(_ context.Context, t harness.Trace) {
		m.ToolCall(t.Tool, outcomeOf(t), t.Duration)
	})
}

func outcomeOf(t harness.Trace) Outcome {
	switch {
	case t.Refused:
		return OutcomeRefused
	case t.Failed:
		return OutcomeFailed
	default:
		return OutcomeOK
	}
}

// Turns returns an event observer that records turn-level metrics. Feed it
// every event from a session's stream; it measures a turn from its first
// event to EventDone using the events' own timestamps:
//
//	record := observe.Turns(metrics)
//	for ev := range session.Events() {
//		record(ev)
//		...
//	}
//
// The returned function is for one session's stream and is not safe for
// concurrent use — one session, one observer.
func Turns(m Metrics) func(harness.Event) {
	var turnStart time.Time
	return func(ev harness.Event) {
		if turnStart.IsZero() {
			turnStart = ev.At
		}
		if ev.Type != harness.EventDone {
			return
		}
		elapsed := ev.At.Sub(turnStart)
		turnStart = time.Time{}
		iterations := 0
		if ev.Usage != nil {
			iterations = ev.Usage.Iterations
			m.Tokens(ev.Usage.InputTokens, ev.Usage.OutputTokens,
				ev.Usage.CacheRead, ev.Usage.CacheWrite)
		}
		m.Turn(string(ev.Reason), iterations, elapsed)
	}
}
