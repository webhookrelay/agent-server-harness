package evalkit

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/observe"
)

// Config configures an eval run.
type Config struct {
	// Provider is the model under evaluation. Must be safe for concurrent
	// use; every bundled provider is.
	Provider llm.Provider
	// Environment supplies each trial's world. Required.
	Environment Environment
	// Judge grades judge checks. Nil fails judge checks loudly; typically
	// the same endpoint, sometimes a stronger model.
	Judge llm.Provider
	// Trials is how many times each scenario runs. The model is the only
	// nondeterminism, so >1 trial measures reliability: the report carries
	// pass@1 (mean) and pass^k (all trials green). Zero means 1.
	Trials int
	// Concurrency is how many trials run at once. Trials are fully isolated
	// (each has its own environment), so this is purely a throughput knob —
	// and because every trial shares the same system-prompt-and-tools
	// prefix, concurrent trials also raise the provider's prompt-cache hit
	// rate. Zero means 8.
	Concurrency int
	// TurnTimeout bounds one turn unless the scenario overrides it. Zero
	// means 5 minutes.
	TurnTimeout time.Duration
	// MaxIterations is the default per-turn loop cap. Zero means 16.
	MaxIterations int
	// Logger is optional. A host with its own logging library bridges it in
	// with observe.ToSlog.
	Logger *slog.Logger
	// Metrics, when set, receives the same tool-call and turn measurements a
	// production host would scrape — observe.NewPrometheus is the usual
	// implementation. Optional.
	Metrics observe.Metrics
	// OnEvent, when set, observes every session event as it happens —
	// progress display, not part of grading. It is called from concurrent
	// trials and must be safe for that.
	OnEvent func(scenario string, trial int, ev harness.Event)
}

func (c Config) withDefaults() Config {
	if c.Trials <= 0 {
		c.Trials = 1
	}
	if c.Concurrency <= 0 {
		c.Concurrency = 8
	}
	if c.TurnTimeout <= 0 {
		c.TurnTimeout = 5 * time.Minute
	}
	if c.MaxIterations <= 0 {
		c.MaxIterations = 16
	}
	if c.Logger == nil {
		// The transcript is the artifact; session logs stay quiet by default.
		c.Logger = slog.New(slog.DiscardHandler)
	}
	return c
}

// Run executes every scenario cfg.Trials times, cfg.Concurrency trials at a
// time, and returns the report. Cancellation stops unstarted trials; running
// ones finish their grade.
func Run(ctx context.Context, cfg Config, scenarios []*Scenario) (*Report, error) {
	if cfg.Provider == nil {
		return nil, fmt.Errorf("evalkit: Config.Provider is required")
	}
	if cfg.Environment == nil {
		return nil, fmt.Errorf("evalkit: Config.Environment is required")
	}
	cfg = cfg.withDefaults()

	report := &Report{
		Model:       cfg.Provider.Name(),
		Environment: cfg.Environment.Name(),
		Trials:      cfg.Trials,
		StartedAt:   time.Now().UTC(),
	}

	// Every (scenario, trial) pair is one independent job writing to its own
	// slot, so the pool needs no result lock and the report keeps scenario
	// order regardless of completion order.
	results := make([][]TrialResult, len(scenarios))
	type job struct{ si, ti int }
	jobs := make(chan job)

	var wg sync.WaitGroup
	for w := 0; w < cfg.Concurrency; w++ {
		wg.Go(func() {
			for j := range jobs {
				if ctx.Err() != nil {
					continue // drain; the placeholder result stands
				}
				results[j.si][j.ti] = runTrial(ctx, cfg, scenarios[j.si], j.ti+1)
			}
		})
	}

	for si := range scenarios {
		results[si] = make([]TrialResult, cfg.Trials)
		for ti := 0; ti < cfg.Trials; ti++ {
			results[si][ti] = TrialResult{Trial: ti + 1, Error: "not run: canceled"}
			jobs <- job{si, ti}
		}
	}
	close(jobs)
	wg.Wait()

	for si, sc := range scenarios {
		sr := ScenarioResult{Name: sc.Name, Description: sc.Description, Trials: results[si]}
		sr.finalize()
		report.Scenarios = append(report.Scenarios, sr)
	}
	report.finalize()
	report.FinishedAt = time.Now().UTC()
	return report, ctx.Err()
}

// runTrial is one full agent conversation against a fresh environment.
func runTrial(ctx context.Context, cfg Config, sc *Scenario, trial int) TrialResult {
	started := time.Now()
	tr := TrialResult{Trial: trial}
	fail := func(format string, args ...any) TrialResult {
		tr.Error = fmt.Sprintf(format, args...)
		tr.DurationMs = time.Since(started).Milliseconds()
		return tr
	}

	world, err := cfg.Environment.Start(&sc.Seed)
	if err != nil {
		return fail("starting environment: %v", err)
	}
	defer world.Close()
	if binder, ok := world.(ProviderBinder); ok {
		if err := binder.BindProvider(cfg.Provider); err != nil {
			return fail("binding provider to environment: %v", err)
		}
	}

	kit, err := harness.NewKit(world.Tools()...)
	if err != nil {
		return fail("assembling kit: %v", err)
	}
	// The kit-level capture feeds tool_called checks: it sees every call
	// that executed, including ones a code-mode program made, which never
	// surface as session events.
	var executedMu sync.Mutex
	var executed []executedCall
	kit = kit.Guarded(func(next harness.Runner) harness.Runner {
		return func(ctx context.Context, call harness.Call) harness.Output {
			out := next(ctx, call)
			executedMu.Lock()
			executed = append(executed, executedCall{
				Tool: call.Tool, Args: append([]byte(nil), call.Args...),
			})
			executedMu.Unlock()
			return out
		}
	})
	recordTurn := func(harness.Event) {}
	if cfg.Metrics != nil {
		kit = kit.Guarded(observe.Guard(cfg.Metrics))
		recordTurn = observe.Turns(cfg.Metrics)
	}
	// The finished kit goes back to the environment for groups that dispatch
	// into it (code mode) — after guarding, or programs would skip the chain.
	if binder, ok := world.(KitBinder); ok {
		binder.Bind(kit)
	}

	grant, err := harness.GrantByName(sc.grantName())
	if err != nil {
		return fail("%v", err)
	}
	if shaper, ok := world.(GrantShaper); ok && !grant.Empty() {
		grant = shaper.ShapeGrant(grant)
	}

	budget := harness.Budget{
		MaxIterations: sc.Budget.MaxIterations,
		TurnTimeout:   sc.turnTimeout(cfg.TurnTimeout),
	}
	if budget.MaxIterations <= 0 {
		budget.MaxIterations = cfg.MaxIterations
	}

	session, err := harness.NewSession(ctx, harness.Setup{
		Provider: cfg.Provider,
		Kit:      kit,
		Grant:    grant,
		Prompt:   harness.BuildPrompt(cfg.Environment.Brief(grant)),
		Logger:   cfg.Logger,
		// Stable per trial, so a trial's own requests share cache affinity
		// on providers that route by prompt_cache_key.
		SessionID: fmt.Sprintf("eval-%s-t%d", sc.Name, trial),
		TurnContext: func() func(context.Context) string {
			if tc, ok := world.(TurnContexter); ok {
				return tc.TurnContext
			}
			return nil
		}(),
		OnInference: func(trace harness.InferenceTrace) {
			tr.Inferences = append(tr.Inferences, inferenceResult(trace))
			if metrics, ok := cfg.Metrics.(observe.InferenceMetrics); ok {
				metrics.Inference(trace)
			}
		},
	}, budget)
	if err != nil {
		return fail("starting session: %v", err)
	}
	defer session.Close()

	facts := &trialFacts{prompt: strings.Join(sc.prompts(), "\n---\n")}

	for turnIndex, prompt := range sc.prompts() {
		if preparer, ok := world.(TurnPreparer); ok {
			preparer.BeforeTurn(turnIndex + 1)
		}
		turnStarted := time.Now()
		if err := session.Send(prompt); err != nil {
			return fail("sending prompt: %v", err)
		}
		var turnText []string
	turn:
		for ev := range session.Events() {
			recordTurn(ev)
			// Deltas are presentation; the complete EventText is the record.
			// Keeping them would triple every transcript for no extra facts.
			if ev.Type == harness.EventTextDelta {
				continue
			}
			if cfg.OnEvent != nil {
				cfg.OnEvent(sc.Name, trial, ev)
			}
			facts.events = append(facts.events, ev)
			tr.Transcript = append(tr.Transcript, transcriptEntry(ev))
			switch ev.Type {
			case harness.EventText:
				turnText = append(turnText, ev.Text)
			case harness.EventDone:
				tr.AgentDurationMs += time.Since(turnStarted).Milliseconds()
				facts.stop = ev.Reason
				if ev.Usage != nil {
					tr.Iterations += ev.Usage.Iterations
					tr.ToolCalls += ev.Usage.ToolCalls
					tr.InputTokens += ev.Usage.InputTokens
					tr.OutputTokens += ev.Usage.OutputTokens
					tr.CacheRead += ev.Usage.CacheRead
					tr.CacheWrite += ev.Usage.CacheWrite
					tr.ModelCalls += ev.Usage.ModelCalls
					tr.ModelFailures += ev.Usage.ModelFailures
					tr.ModelLatencyMs += ev.Usage.ModelLatencyMs
					tr.TTFTSamples += ev.Usage.TTFTSamples
					tr.TTFTTotalMs += ev.Usage.TTFTTotalMs
					tr.GenerationMs += ev.Usage.GenerationMs
					tr.TimedOutputTokens += ev.Usage.TimedOutputTokens
				}
				break turn
			}
		}
		// The answer graded is the last turn's prose: that is what a user
		// would read as the reply.
		facts.answer = strings.Join(turnText, "\n")
	}

	tr.Stop = string(facts.stop)
	tr.Answer = facts.answer
	facts.inputTokens, facts.cacheRead = tr.InputTokens, tr.CacheRead
	executedMu.Lock()
	facts.executed = executed
	tr.ExecutedCalls = len(executed)
	executedMu.Unlock()

	tr.Passed = true
	for _, c := range sc.Checks {
		res := evaluate(ctx, c, facts, world, cfg.Judge)
		tr.Checks = append(tr.Checks, res)
		if !res.Passed && !res.Optional {
			tr.Passed = false
		}
	}
	tr.DurationMs = time.Since(started).Milliseconds()
	return tr
}

func inferenceResult(trace harness.InferenceTrace) InferenceResult {
	out := InferenceResult{
		Provider: trace.Provider, Attempt: trace.Attempt, Failed: trace.Failed,
		StopReason: string(trace.StopReason), LatencyMs: trace.Latency.Milliseconds(),
		GenerationMs: trace.GenerationDuration().Milliseconds(),
		InputTokens:  trace.Usage.InputTokens, OutputTokens: trace.Usage.OutputTokens,
		CacheRead: trace.Usage.CacheRead, CacheWrite: trace.Usage.CacheWrite,
		OutputTokensPerSecond: trace.OutputTokensPerSecond(),
	}
	if trace.HasTTFT {
		ms := trace.TTFT.Milliseconds()
		out.TTFTMs = &ms
	}
	return out
}

func transcriptEntry(ev harness.Event) TranscriptEntry {
	e := TranscriptEntry{
		Type: string(ev.Type), Tool: ev.Tool, Needs: ev.Needs,
		Summary: ev.Summary, IsError: ev.IsError, Iteration: ev.Iteration,
	}
	if ev.Type == harness.EventText || ev.Type == harness.EventError {
		e.Text = ev.Text
	}
	if len(ev.Input) > 0 {
		e.Args = string(ev.Input)
	}
	if ev.Type == harness.EventDone {
		e.Text = string(ev.Reason)
	}
	return e
}
