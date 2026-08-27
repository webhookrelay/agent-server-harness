package harnesstest

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/stretchr/testify/suite"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

// LoopSuite validates the session loop's contract with probe tools and a
// scripted model. It builds its own kit — three harmless probes that only
// count invocations — so it can prove the negative claims that matter: a
// truncated call was never executed, a refused call never ran, a panic never
// left the call.
//
//	suite.Run(t, &harnesstest.LoopSuite{})
//
// A host with a guard chain passes it in via Guards to prove the chain
// preserves these invariants; a chain that swallows refusals or reorders
// results will fail here before it fails in production.
type LoopSuite struct {
	suite.Suite

	// Guards are layered onto the probe kit, outermost first. Optional.
	Guards []harness.Guard
	// Budget bounds each probe turn. Zero fields take harness defaults,
	// except where a test needs its own (the iteration test sets its own cap).
	Budget harness.Budget
}

// probeRig is one test's isolated world: fresh counters, fresh kit.
type probeRig struct {
	reads  atomic.Int32
	writes atomic.Int32
	kit    *harness.Kit
}

func (s *LoopSuite) rig() *probeRig {
	r := &probeRig{}
	read := harness.Tool{
		Name:    "probe_read",
		Purpose: "Read the probe value.",
		Params:  harness.NoParams(),
		Needs:   harness.Need(harness.DomainDocs, harness.See),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			r.reads.Add(1)
			return harness.Say("probe data"), nil
		},
	}
	write := harness.Tool{
		Name:    "probe_write",
		Purpose: "Write the probe value.",
		Params:  harness.NoParams(),
		Needs:   harness.Need(harness.DomainRouting, harness.Change),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			r.writes.Add(1)
			return harness.Say("written"), nil
		},
	}
	panics := harness.Tool{
		Name:    "probe_panic",
		Purpose: "Crash on purpose.",
		Params:  harness.NoParams(),
		Needs:   harness.Need(harness.DomainDocs, harness.See),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			panic("deliberate probe panic")
		},
	}
	kit, err := harness.NewKit([]harness.Tool{read, write, panics})
	s.Require().NoError(err)
	r.kit = kit.Guarded(s.Guards...)
	return r
}

// grant lets the probes read but not write, so the refusal path is reachable.
func (s *LoopSuite) grant() harness.Grant {
	return harness.NewGrant("probe", harness.Need(harness.DomainDocs, harness.See))
}

// run drives one turn to completion and returns every event.
func (s *LoopSuite) run(prov llm.Provider, r *probeRig, budget harness.Budget) []harness.Event {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	session, err := harness.NewSession(ctx, harness.Setup{
		Provider: prov,
		Kit:      r.kit,
		Grant:    s.grant(),
		Prompt:   "You are a probe agent under test.",
	}, budget)
	s.Require().NoError(err)
	defer session.Close()

	s.Require().NoError(session.Send("probe"))
	var events []harness.Event
	for ev := range session.Events() {
		events = append(events, ev)
		if ev.Type == harness.EventDone {
			return events
		}
	}
	s.Require().FailNow("the event stream closed without an EventDone")
	return nil
}

func (s *LoopSuite) done(events []harness.Event) harness.Event {
	s.Require().NotEmpty(events)
	last := events[len(events)-1]
	s.Require().Equal(harness.EventDone, last.Type)
	return last
}

// TestToolResultsReturnAsOneUserMessage: all results for one assistant turn
// must go back in a single user message. Splitting them teaches the model to
// stop calling tools in parallel — a regression invisible in events, visible
// only in what the provider was sent.
func (s *LoopSuite) TestToolResultsReturnAsOneUserMessage() {
	r := s.rig()
	prov := Script(
		Respond(&llm.Response{
			Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "a", Name: "probe_read", Input: json.RawMessage(`{}`)},
				{ID: "b", Name: "probe_read", Input: json.RawMessage(`{}`)},
			}},
			StopReason: llm.StopToolUse,
		}),
		Text("done"),
	)
	events := s.run(prov, r, s.Budget)
	s.Equal(harness.StopCauseComplete, s.done(events).Reason)

	reqs := prov.Requests()
	s.Require().Len(reqs, 2)
	last := reqs[1].Messages[len(reqs[1].Messages)-1]
	s.Equal(llm.RoleUser, last.Role)
	s.Len(last.ToolResults, 2, "results for one turn were not returned together")
	s.EqualValues(2, r.reads.Load())
}

// TestTruncatedCallsAreNotExecuted: a turn cut off at max tokens may carry a
// half-written call. Executing it acts on arguments the model never finished.
func (s *LoopSuite) TestTruncatedCallsAreNotExecuted() {
	r := s.rig()
	prov := Script(
		Truncated("t1", "probe_read", `{}`),
		Text("recovered"),
	)
	events := s.run(prov, r, s.Budget)
	s.Equal(harness.StopCauseComplete, s.done(events).Reason)
	s.EqualValues(0, r.reads.Load(), "a truncated tool call was executed")

	reqs := prov.Requests()
	s.Require().Len(reqs, 2)
	last := reqs[1].Messages[len(reqs[1].Messages)-1]
	s.Require().Len(last.ToolResults, 1, "the truncated call got no answer; the model would stall")
	s.True(last.ToolResults[0].IsError, "the model was not told its call did not run")
}

// TestRefusalCarriesTheMissingScope: the refusal event must name the exact
// missing access, because that string is what a host turns into an approval
// question.
func (s *LoopSuite) TestRefusalCarriesTheMissingScope() {
	r := s.rig()
	prov := Script(
		ToolCall("w1", "probe_write", `{}`),
		Text("understood, I cannot do that"),
	)
	events := s.run(prov, r, s.Budget)

	var refusal *harness.Event
	for i := range events {
		if events[i].Type == harness.EventRefused {
			refusal = &events[i]
		}
	}
	s.Require().NotNil(refusal, "no EventRefused was emitted")
	s.Equal("probe_write", refusal.Tool)
	s.Equal("routing:change", refusal.Needs)
	s.EqualValues(0, r.writes.Load(), "a refused tool still executed")
}

// TestPanicIsContained: a tool panic must reach the model as a failed result,
// not take down the session or the process.
func (s *LoopSuite) TestPanicIsContained() {
	r := s.rig()
	prov := Script(
		ToolCall("p1", "probe_panic", `{}`),
		Text("that tool crashed, moving on"),
	)
	events := s.run(prov, r, s.Budget)
	s.Equal(harness.StopCauseComplete, s.done(events).Reason,
		"a tool panic ended the session instead of the call")

	var crashed bool
	for _, ev := range events {
		if ev.Type == harness.EventToolResult && ev.Tool == "probe_panic" && ev.IsError {
			crashed = true
		}
	}
	s.True(crashed, "the panic was not surfaced as a failed tool result")
}

// TestIterationBudgetStopsHonestly: exhausting the step budget must be
// reported as such — never as a completed turn.
func (s *LoopSuite) TestIterationBudgetStopsHonestly() {
	r := s.rig()
	prov := Script(
		ToolCall("i1", "probe_read", `{}`),
		ToolCall("i2", "probe_read", `{}`),
		ToolCall("i3", "probe_read", `{}`),
	)
	budget := s.Budget
	budget.MaxIterations = 2
	events := s.run(prov, r, budget)
	done := s.done(events)
	s.Equal(harness.StopCauseMaxIter, done.Reason)

	var told bool
	for _, ev := range events {
		if ev.Type == harness.EventText && ev.Text != "" && ev.Iteration == 0 {
			// The stop explanation is emitted outside any iteration.
			told = true
		}
	}
	s.True(told, "the budget stop was silent; the user would assume success")
}

// TestFinalStepIsAToolLessWrapUp: on the last budgeted step the model gets a
// wrap-up notice and no tools, so the turn ends with its own honest summary —
// and the loop must not then paste a canned "ran out of steps" line over it.
func (s *LoopSuite) TestFinalStepIsAToolLessWrapUp() {
	r := s.rig()
	prov := Script(
		ToolCall("w1", "probe_read", `{}`),
		Text("I finished the first read; the remaining checks are not done."),
	)
	budget := s.Budget
	budget.MaxIterations = 2
	events := s.run(prov, r, budget)

	done := s.done(events)
	s.Equal(harness.StopCauseMaxIter, done.Reason,
		"a budget-limited turn must never report itself complete")

	reqs := prov.Requests()
	s.Require().Len(reqs, 2)
	s.Empty(reqs[1].Tools, "tools were still advertised on the wrap-up step")
	last := reqs[1].Messages[len(reqs[1].Messages)-1]
	s.Contains(last.Text, "final step", "the model was not told to wrap up")

	var sawWrapUp, sawCanned bool
	for _, ev := range events {
		if ev.Type != harness.EventText {
			continue
		}
		if ev.Text == "I finished the first read; the remaining checks are not done." {
			sawWrapUp = true
		}
		if ev.Iteration == 0 && ev.Text != "" {
			sawCanned = true
		}
	}
	s.True(sawWrapUp, "the model's wrap-up was not emitted")
	s.False(sawCanned, "the canned step-limit line was pasted over the model's own wrap-up")
}

// TestProviderFailureEndsTheTurnHonestly: a terminal provider error is a
// provider_failure stop, surfaced as an error event.
func (s *LoopSuite) TestProviderFailureEndsTheTurnHonestly() {
	r := s.rig()
	prov := Script(Fail(errors.New("model backend on fire")))
	events := s.run(prov, r, s.Budget)
	s.Equal(harness.StopCauseProviderFail, s.done(events).Reason)
}

// TestIdenticalRepeatsAreInterrupted: the same tool with byte-identical
// arguments, over and over, is a stuck model. The loop must answer the
// repeat with an error the model can act on instead of burning budget.
func (s *LoopSuite) TestIdenticalRepeatsAreInterrupted() {
	r := s.rig()
	prov := Script(
		ToolCall("r1", "probe_read", `{"q":"same"}`),
		ToolCall("r2", "probe_read", `{"q":"same"}`),
		ToolCall("r3", "probe_read", `{"q":"same"}`), // third identical: blocked
		Text("I was going in circles; changing approach."),
	)
	events := s.run(prov, r, s.Budget)
	s.Equal(harness.StopCauseComplete, s.done(events).Reason)
	s.EqualValues(2, r.reads.Load(), "the third identical call should not have executed")

	reqs := prov.Requests()
	s.Require().Len(reqs, 4)
	last := reqs[3].Messages[len(reqs[3].Messages)-1]
	s.Require().Len(last.ToolResults, 1)
	s.True(last.ToolResults[0].IsError, "the model was not told its repeat was blocked")
	s.Contains(last.ToolResults[0].Content, "identical arguments",
		"the block gives the model nothing to act on")
}

// TestAlternatingCallsAreNotFlaggedAsALoop: varying arguments is exploration,
// not a doom loop; only consecutive identical calls count.
func (s *LoopSuite) TestAlternatingCallsAreNotFlaggedAsALoop() {
	r := s.rig()
	prov := Script(
		ToolCall("a1", "probe_read", `{"q":"one"}`),
		ToolCall("a2", "probe_read", `{"q":"two"}`),
		ToolCall("a3", "probe_read", `{"q":"one"}`),
		ToolCall("a4", "probe_read", `{"q":"two"}`),
		Text("done exploring"),
	)
	events := s.run(prov, r, s.Budget)
	s.Equal(harness.StopCauseComplete, s.done(events).Reason)
	s.EqualValues(4, r.reads.Load(), "distinct arguments were wrongly treated as a loop")
}

// TestRetryableFailureIsRetried: an error the provider marks transient gets
// another attempt instead of ending the turn.
func (s *LoopSuite) TestRetryableFailureIsRetried() {
	r := s.rig()
	prov := Script(
		Fail(llm.Retryable(errors.New("429, calm down"))),
		Text("recovered on retry"),
	)
	events := s.run(prov, r, s.Budget)
	s.Equal(harness.StopCauseComplete, s.done(events).Reason)
	s.Equal(2, prov.Calls(), "the transient failure was not retried")

	var retried bool
	for _, ev := range events {
		if ev.Type == harness.EventRetry && ev.Attempt == 1 && ev.Text != "" {
			retried = true
		}
	}
	s.True(retried, "the retry was invisible; a host's spinner has nothing to say")
}

// TestContextOverflowStopsHonestly: an overflowing conversation must say so —
// not retry (same bytes, same overflow), not claim completion.
func (s *LoopSuite) TestContextOverflowStopsHonestly() {
	r := s.rig()
	prov := Script(Fail(llm.ContextOverflow(errors.New("prompt is too long: 250000 tokens"))))
	events := s.run(prov, r, s.Budget)
	s.Equal(harness.StopCauseOverflow, s.done(events).Reason)
	s.Equal(1, prov.Calls(), "an overflow was retried; it can only overflow again")
}
