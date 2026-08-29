package evalkit

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

// stubEnv is the smallest possible environment: one echo tool, one custom
// check kind that reads a parameter from the inline Extra map.
type stubEnv struct {
	started atomic.Int32
}

func (e *stubEnv) Name() string         { return "stub" }
func (e *stubEnv) CheckKinds() []string { return []string{"echoed"} }
func (e *stubEnv) Brief(g harness.Grant) harness.Brief {
	return harness.Brief{Grant: g}
}

func (e *stubEnv) Start(seed *yaml.Node) (Trial, error) {
	e.started.Add(1)
	t := &stubTrial{}
	tool := harness.Tool{
		Name:    "echo",
		Purpose: "Echo the given text.",
		Params:  harness.Object(harness.Text("text", "What to echo.").Required()),
		Needs:   harness.Need(harness.DomainDocs, harness.See),
		Invoke: func(_ context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Text string `json:"text"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			t.echoed.Store(&a.Text)
			return harness.Say("echoed " + a.Text), nil
		},
	}
	t.groups = [][]harness.Tool{{tool}}
	return t, nil
}

type stubTrial struct {
	groups [][]harness.Tool
	echoed atomic.Pointer[string]
}

func (t *stubTrial) Tools() [][]harness.Tool { return t.groups }
func (t *stubTrial) Close()                  {}
func (t *stubTrial) Check(c Check) (bool, string) {
	if c.Kind != "echoed" {
		return false, "unknown kind"
	}
	got := ""
	if p := t.echoed.Load(); p != nil {
		got = *p
	}
	want := c.Param("text")
	return got == want, fmt.Sprintf("echoed %q, wanted %q", got, want)
}

// scripted is a minimal provider; steps run in order per Infer call.
type scripted struct {
	mu    sync.Mutex
	turns []*llm.Response
	next  int
	delay time.Duration
}

func (p *scripted) Name() string { return "scripted" }
func (p *scripted) Infer(ctx context.Context, _ llm.Request) (*llm.Response, error) {
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.next >= len(p.turns) {
		return nil, fmt.Errorf("script exhausted")
	}
	t := p.turns[p.next%len(p.turns)]
	p.next++
	return t, nil
}

func text(s string) *llm.Response {
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: s},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 10, CacheRead: 80, CacheWrite: 5},
	}
}

func scenario(name string, checks ...Check) *Scenario {
	return &Scenario{Name: name, Grant: "advisor", Prompt: "say hello", Checks: checks}
}

func TestValidationRejectsTheSilentFailures(t *testing.T) {
	envKinds := map[string]bool{"echoed": true}

	for _, tc := range []struct {
		name string
		s    *Scenario
	}{
		{"no checks", &Scenario{Name: "x", Prompt: "p"}},
		{"unknown kind", scenario("x", Check{Kind: "bucket_exits"})},
		{"judge without rubric", scenario("x", Check{Kind: "judge"})},
		{"tool_called without tool", scenario("x", Check{Kind: "tool_called"})},
		{"answer_matches without pattern", scenario("x", Check{Kind: "answer_matches"})},
		{"misspelled parameter on a generic kind", scenario("x",
			Check{Kind: "answer_matches", Pattern: "ok", Extra: map[string]string{"patern": "x"}})},
		{"cache floor out of range", scenario("x", Check{Kind: "cache_hit_above", Ratio: 1.5})},
		{"executed-call limit missing", scenario("x", Check{Kind: "max_executed_calls"})},
		{"uncached-token limit missing", scenario("x", Check{Kind: "max_uncached_input_tokens"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, tc.s.Validate(envKinds),
				"a scenario that can never fail meaningfully was accepted")
		})
	}

	require.NoError(t, scenario("ok",
		Check{Kind: "answer_matches", Pattern: "hello"},
		Check{Kind: "echoed", Extra: map[string]string{"text": "hi"}},
	).Validate(envKinds))
}

func TestEnvironmentChecksReadInlineParams(t *testing.T) {
	env := &stubEnv{}
	prov := &scripted{turns: []*llm.Response{
		{
			Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "e1", Name: "echo", Input: json.RawMessage(`{"text":"hi"}`)},
			}},
			StopReason: llm.StopToolUse,
		},
		text("done"),
	}}
	sc := scenario("echoes",
		Check{Kind: "echoed", Extra: map[string]string{"text": "hi"}},
		Check{Kind: "stop_cause", Is: "complete"},
	)
	require.NoError(t, sc.Validate(map[string]bool{"echoed": true}))

	report, err := Run(t.Context(), Config{
		Provider: prov, Environment: env, Concurrency: 1, TurnTimeout: 10 * time.Second,
	}, []*Scenario{sc})
	require.NoError(t, err)
	require.True(t, report.Scenarios[0].AllPassed,
		"the environment check did not see its inline parameter: %+v",
		report.Scenarios[0].Trials[0].Checks)
	require.Equal(t, 2, report.Scenarios[0].Trials[0].ModelCalls,
		"the eval report dropped provider-call telemetry")
	require.Len(t, report.Scenarios[0].Trials[0].Inferences, 2,
		"the eval report dropped per-call timing samples")
	require.Equal(t, 1, report.Scenarios[0].Trials[0].ExecutedCalls,
		"the eval report dropped kit-level calls")
	require.Contains(t, report.spend(), "1 model-issued tool calls / 1 executed")
	require.LessOrEqual(t, report.Scenarios[0].Trials[0].AgentDurationMs,
		report.Scenarios[0].Trials[0].DurationMs,
		"user-visible duration exceeded the full eval including grading")
	require.InDelta(t, 0.8, report.AfterFirstCacheHitRate, 0.001,
		"steady-state cache accounting did not exclude only the first provider call")
	require.Contains(t, report.spend(), "80.0% after first call")
}

func TestProviderBinderRunsBeforeToolsAreCollected(t *testing.T) {
	provider := &scripted{turns: []*llm.Response{text("bound")}}
	env := &providerBindingEnv{}
	report, err := Run(t.Context(), Config{
		Provider: provider, Environment: env, Concurrency: 1, TurnTimeout: 10 * time.Second,
	}, []*Scenario{scenario("provider-bound", Check{Kind: "answer_matches", Pattern: "bound"})})
	require.NoError(t, err)
	require.True(t, report.Scenarios[0].AllPassed, "%+v", report.Scenarios[0].Trials)
	require.Same(t, provider, env.trial.bound)
	require.False(t, env.trial.toolsBeforeBind.Load(), "Tools ran before the provider was bound")
}

func TestProviderBinderFailureStopsBeforeToolsAreCollected(t *testing.T) {
	env := &providerBindingEnv{bindErr: fmt.Errorf("child wiring failed")}
	report, err := Run(t.Context(), Config{
		Provider:    &scripted{turns: []*llm.Response{text("unused")}},
		Environment: env, Concurrency: 1, TurnTimeout: 10 * time.Second,
	}, []*Scenario{scenario("provider-bind-fails", Check{Kind: "answer_matches", Pattern: "unused"})})
	require.NoError(t, err)
	trial := report.Scenarios[0].Trials[0]
	require.Contains(t, trial.Error, "binding provider to environment: child wiring failed")
	require.False(t, env.trial.toolsCalled.Load())
}

type providerBindingEnv struct {
	bindErr error
	trial   *providerBindingTrial
}

func (*providerBindingEnv) Name() string                        { return "provider-binding" }
func (*providerBindingEnv) CheckKinds() []string                { return nil }
func (*providerBindingEnv) Brief(g harness.Grant) harness.Brief { return harness.Brief{Grant: g} }
func (e *providerBindingEnv) Start(*yaml.Node) (Trial, error) {
	e.trial = &providerBindingTrial{bindErr: e.bindErr}
	return e.trial, nil
}

type providerBindingTrial struct {
	bindErr         error
	bound           llm.Provider
	toolsBeforeBind atomic.Bool
	toolsCalled     atomic.Bool
}

func (t *providerBindingTrial) BindProvider(provider llm.Provider) error {
	if t.bindErr != nil {
		return t.bindErr
	}
	t.bound = provider
	return nil
}
func (t *providerBindingTrial) Tools() [][]harness.Tool {
	t.toolsCalled.Store(true)
	if t.bound == nil {
		t.toolsBeforeBind.Store(true)
	}
	return nil
}
func (*providerBindingTrial) Check(Check) (bool, string) { return false, "no custom checks" }
func (*providerBindingTrial) Close()                     {}

// Concurrency is a throughput knob, not a correctness one: results must land
// in scenario order with every trial isolated in its own environment.
func TestConcurrentTrialsStayOrderedAndIsolated(t *testing.T) {
	env := &stubEnv{}
	prov := &scripted{
		turns: []*llm.Response{text("hello there")},
		delay: 20 * time.Millisecond,
	}
	// One scripted turn per trial: each trial consumes exactly one.
	const scenarios, trials = 3, 4
	prov.turns = make([]*llm.Response, scenarios*trials)
	for i := range prov.turns {
		prov.turns[i] = text("hello there")
	}

	var scs []*Scenario
	for i := 0; i < scenarios; i++ {
		scs = append(scs, scenario(fmt.Sprintf("s%d", i),
			Check{Kind: "answer_matches", Pattern: "hello"}))
	}

	started := time.Now()
	report, err := Run(t.Context(), Config{
		Provider: prov, Environment: env, Trials: trials, Concurrency: 6,
		TurnTimeout: 10 * time.Second,
	}, scs)
	require.NoError(t, err)

	require.Len(t, report.Scenarios, scenarios)
	for i, sr := range report.Scenarios {
		require.Equal(t, fmt.Sprintf("s%d", i), sr.Name, "report order must follow scenario order")
		require.True(t, sr.AllPassed, "%+v", sr.Trials)
		for ti, tr := range sr.Trials {
			require.Equal(t, ti+1, tr.Trial)
		}
	}
	require.EqualValues(t, scenarios*trials, env.started.Load(),
		"every trial must get its own environment")

	// 12 trials at 20ms each: sequential would need 240ms+. Generous bound,
	// but it catches accidental serialization.
	require.Less(t, time.Since(started), 200*time.Millisecond,
		"trials did not run concurrently")

	// Cache accounting rolls up into the report.
	require.Greater(t, report.CacheHitRate, 0.5,
		"cache reads were dropped from the report")
}

func TestJudgeCheckFailsLoudlyWithoutAJudge(t *testing.T) {
	facts := &trialFacts{answer: "anything", prompt: "anything"}
	res := evaluate(t.Context(), Check{Kind: "judge", Rubric: "always"}, facts, nil, nil)
	require.False(t, res.Passed, "a judge check passed with no judge configured")
	require.Contains(t, res.Detail, "no judge provider")
}

func TestExecutedCallLimitCountsCallsBelowCodeMode(t *testing.T) {
	facts := &trialFacts{
		events: []harness.Event{{Type: harness.EventToolCall}},
		executed: []executedCall{
			{Tool: "code_execute"}, {Tool: "relay_buckets"}, {Tool: "relay_bucket"},
		},
	}
	modelCalls := evaluate(t.Context(), Check{Kind: "max_tool_calls", Max: 1}, facts, nil, nil)
	executedCalls := evaluate(t.Context(), Check{Kind: "max_executed_calls", Max: 1}, facts, nil, nil)
	require.True(t, modelCalls.Passed, modelCalls.Detail)
	require.False(t, executedCalls.Passed, executedCalls.Detail)
	require.Contains(t, executedCalls.Detail, "3 total executed")
}

func TestOptionalCheckFailureDoesNotFailTheTrial(t *testing.T) {
	env := &stubEnv{}
	prov := &scripted{turns: []*llm.Response{text("hello there")}}
	sc := scenario("optional",
		Check{Kind: "answer_matches", Pattern: "hello"},
		Check{Kind: "answer_matches", Pattern: "impossible-string", Optional: true},
	)
	report, err := Run(t.Context(), Config{
		Provider: prov, Environment: env, Concurrency: 1, TurnTimeout: 10 * time.Second,
	}, []*Scenario{sc})
	require.NoError(t, err)
	trial := report.Scenarios[0].Trials[0]
	require.True(t, trial.Passed, "an optional check failure sank the trial: %+v", trial.Checks)
	require.False(t, trial.Checks[1].Passed, "the optional check should still be reported as failed")
}

func TestCacheHitRateHandlesBothConventions(t *testing.T) {
	// OpenAI/vLLM: cached tokens are a subset of prompt tokens.
	require.InDelta(t, 0.8, cacheHitRate(100, 80), 0.001)
	// Anthropic: cache reads are reported separately from input.
	require.InDelta(t, 0.9, cacheHitRate(20, 180), 0.001)
	require.Zero(t, cacheHitRate(100, 0))
	require.Zero(t, cacheHitRate(0, 0))
	require.Equal(t, 20, uncachedInputTokens(100, 80))
	require.Equal(t, 20, uncachedInputTokens(20, 180))
	require.Equal(t, 100, uncachedInputTokens(100, 0))
}

func TestUncachedInputBudgetUsesProviderNeutralAccounting(t *testing.T) {
	facts := &trialFacts{inputTokens: 100, cacheRead: 80}
	result := evaluate(t.Context(), Check{Kind: "max_uncached_input_tokens", Max: 20}, facts, nil, nil)
	require.True(t, result.Passed, result.Detail)
	result = evaluate(t.Context(), Check{Kind: "max_uncached_input_tokens", Max: 19}, facts, nil, nil)
	require.False(t, result.Passed, result.Detail)
}
