// Package wait gives the agent a bounded pause: "wait a few seconds, then
// look again". It is the polling primitive a product agent needs when the
// world changes on its own timetable — a delivery still in flight, a
// destination that answers late, a queue that drains — without inventing a
// scheduler. Each wait is one tool call with a hard ceiling, cancelled with
// the turn, so budgets stay honest: waiting spends wall clock, never tokens.
package wait

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	harness "github.com/webhookrelay/agent-server-harness"
)

// Domain is the scope every wait needs. It is not in the presets; a host that
// wants the agent to pause adds Need(Domain, Run) to its grant, the same way
// code mode is opted into.
const Domain harness.Domain = "clock"

// Options bound a wait.
type Options struct {
	// Max caps one wait; zero means 60s. The turn's own deadline still applies.
	Max time.Duration
	// Now and Sleep are seams for tests. Nil uses the real clock.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

func (o Options) withDefaults() Options {
	if o.Max <= 0 {
		o.Max = 60 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	return o
}

// Tools returns the wait tool group.
func Tools(opts Options) []harness.Tool {
	o := opts.withDefaults()
	maxSecs := int(o.Max / time.Second)
	if maxSecs < 1 && o.Max > 0 {
		maxSecs = 1
	}
	return []harness.Tool{{
		Name: "wait",
		Purpose: fmt.Sprintf("Pause for a number of seconds (at most %d) before checking something again — a delivery still in flight, a resource that is being created, a destination that answers late. "+
			"Say why you are waiting. Prefer a tool that waits for the specific thing when one exists; use this when there is none.", maxSecs),
		Params: harness.Object(
			harness.Number("seconds", "How long to wait, in whole seconds.").Required(),
			harness.Text("reason", "What you are waiting for, in a few words."),
		),
		Needs: harness.Need(Domain, harness.Run),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Seconds int    `json:"seconds"`
				Reason  string `json:"reason"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Seconds <= 0 {
				return harness.Problem("seconds must be positive"), nil
			}
			// Cap before multiplying by time.Second so an extreme integer
			// cannot overflow time.Duration negative and bypass o.Max.
			var d time.Duration
			capped := false
			if int64(a.Seconds) > int64(o.Max/time.Second) || time.Duration(a.Seconds)*time.Second > o.Max {
				d, capped = o.Max, true
			} else {
				d = time.Duration(a.Seconds) * time.Second
			}
			started := o.Now()
			if err := o.Sleep(ctx, d); err != nil {
				return harness.Problem("the wait was interrupted after %s: %v", o.Now().Sub(started).Round(time.Second), err), nil
			}
			out := harness.Data(map[string]any{
				"waited_seconds": int(d.Seconds()),
				"capped":         capped,
				"reason":         a.Reason,
			})
			if capped {
				return out.As("waited %s (capped from %ds)", d, a.Seconds), nil
			}
			return out.As("waited %s", d), nil
		},
	}}
}
