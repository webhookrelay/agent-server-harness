package evalkit

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// Report is one eval run. It is written as JSON so runs can be diffed; the
// rendered table is a view, never the record.
type Report struct {
	Model       string    `json:"model"`
	Environment string    `json:"environment"`
	Trials      int       `json:"trials"`
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at"`

	Scenarios []ScenarioResult `json:"scenarios"`

	// PassRate is the fraction of all trials that passed.
	PassRate float64 `json:"pass_rate"`
	// ScenariosSolid counts scenarios where every trial passed (pass^k). For
	// an agent that touches customer state, this is the honest headline
	// number: a scenario that passes 2 of 3 trials is not done.
	ScenariosSolid int `json:"scenarios_solid"`
	// CacheHitRate is prompt-cache reads over prompt-shaped tokens for the
	// whole run. Watch it: a stable system-prompt-and-tools prefix should
	// keep it high, and a drop after a prompt or tool change means the run
	// got slower and dearer for a reason worth knowing about.
	CacheHitRate float64 `json:"cache_hit_rate"`
	// UncachedInputTokens is the prompt work the provider did not serve from
	// cache. Unlike a ratio, reducing calls cannot make this look worse merely
	// by shrinking the denominator.
	UncachedInputTokens int `json:"uncached_input_tokens,omitempty"`
	// AfterFirstCacheHitRate removes the cold first provider call from each
	// trial. It exposes steady-state prefix reuse without hiding cold starts
	// from CacheHitRate.
	AfterFirstCacheHitRate float64 `json:"after_first_cache_hit_rate,omitempty"`
}

// ScenarioResult aggregates one scenario's trials.
type ScenarioResult struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Trials      []TrialResult `json:"trials"`
	// PassRate is pass@1 estimated over the trials.
	PassRate float64 `json:"pass_rate"`
	// AllPassed is pass^k: every trial green.
	AllPassed bool `json:"all_passed"`
}

// TrialResult is one conversation, graded.
type TrialResult struct {
	Trial  int  `json:"trial"`
	Passed bool `json:"passed"`
	// Error is a harness-side failure (seeding, wiring); the trial did not
	// run. Distinct from the agent failing the checks.
	Error string `json:"error,omitempty"`

	Stop       string `json:"stop,omitempty"`
	Iterations int    `json:"iterations"`
	ToolCalls  int    `json:"tool_calls"`
	// ExecutedCalls includes calls made inside code mode. ToolCalls counts
	// model-issued decisions, while this is the account/API work they caused.
	ExecutedCalls int `json:"executed_calls,omitempty"`
	InputTokens   int `json:"input_tokens"`
	OutputTokens  int `json:"output_tokens"`
	CacheRead     int `json:"cache_read_tokens,omitempty"`
	CacheWrite    int `json:"cache_write_tokens,omitempty"`
	// AgentDurationMs is user-visible turn time. DurationMs includes grading,
	// including an optional model judge, and measures eval-run throughput.
	AgentDurationMs   int64             `json:"agent_duration_ms,omitempty"`
	DurationMs        int64             `json:"duration_ms"`
	ModelCalls        int               `json:"model_calls,omitempty"`
	ModelFailures     int               `json:"model_failures,omitempty"`
	ModelLatencyMs    int64             `json:"model_latency_ms,omitempty"`
	TTFTSamples       int               `json:"ttft_samples,omitempty"`
	TTFTTotalMs       int64             `json:"ttft_total_ms,omitempty"`
	GenerationMs      int64             `json:"generation_ms,omitempty"`
	TimedOutputTokens int               `json:"timed_output_tokens,omitempty"`
	Inferences        []InferenceResult `json:"inferences,omitempty"`

	Checks []CheckResult `json:"checks"`
	Answer string        `json:"answer,omitempty"`
	// Transcript is the full event stream — the artifact that explains a
	// failure.
	Transcript []TranscriptEntry `json:"transcript,omitempty"`
}

// InferenceResult is one content-free provider timing sample retained in an
// eval report for percentile analysis.
type InferenceResult struct {
	Provider              string  `json:"provider"`
	Attempt               int     `json:"attempt"`
	Failed                bool    `json:"failed,omitempty"`
	StopReason            string  `json:"stop_reason,omitempty"`
	LatencyMs             int64   `json:"latency_ms"`
	TTFTMs                *int64  `json:"ttft_ms,omitempty"`
	GenerationMs          int64   `json:"generation_ms,omitempty"`
	InputTokens           int     `json:"input_tokens,omitempty"`
	OutputTokens          int     `json:"output_tokens,omitempty"`
	CacheRead             int     `json:"cache_read_tokens,omitempty"`
	CacheWrite            int     `json:"cache_write_tokens,omitempty"`
	OutputTokensPerSecond float64 `json:"output_tokens_per_second,omitempty"`
}

// TranscriptEntry is one session event, flattened for JSON.
type TranscriptEntry struct {
	Type      string `json:"type"`
	Iteration int    `json:"iteration,omitempty"`
	Tool      string `json:"tool,omitempty"`
	Args      string `json:"args,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Text      string `json:"text,omitempty"`
	Needs     string `json:"needs,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

func (sr *ScenarioResult) finalize() {
	passed := 0
	for _, t := range sr.Trials {
		if t.Passed {
			passed++
		}
	}
	if len(sr.Trials) > 0 {
		sr.PassRate = float64(passed) / float64(len(sr.Trials))
	}
	sr.AllPassed = passed == len(sr.Trials) && len(sr.Trials) > 0
}

func (r *Report) finalize() {
	total, passed := 0, 0
	for _, sr := range r.Scenarios {
		total += len(sr.Trials)
		for _, t := range sr.Trials {
			if t.Passed {
				passed++
			}
		}
		if sr.AllPassed {
			r.ScenariosSolid++
		}
	}
	if total > 0 {
		r.PassRate = float64(passed) / float64(total)
	}
	in, _, read, _ := r.tokens()
	r.CacheHitRate = cacheHitRate(in, read)
	r.UncachedInputTokens = uncachedInputTokens(in, read)
	warmIn, warmRead := r.afterFirstTokens()
	r.AfterFirstCacheHitRate = cacheHitRate(warmIn, warmRead)
}

// cacheHitRate handles both reporting conventions without knowing the
// provider: OpenAI-style servers count cached tokens inside prompt tokens,
// Anthropic reports them separately. When reads fit inside the input count
// they are treated as a subset; otherwise as additional.
func cacheHitRate(input, cacheRead int) float64 {
	if cacheRead <= 0 {
		return 0
	}
	denom := input
	if cacheRead > input {
		denom = input + cacheRead
	}
	if denom == 0 {
		return 0
	}
	return float64(cacheRead) / float64(denom)
}

// uncachedInputTokens handles the same two provider conventions as
// cacheHitRate: OpenAI includes cached tokens in input; Anthropic reports new
// input and cache reads separately.
func uncachedInputTokens(input, cacheRead int) int {
	if cacheRead <= 0 || cacheRead > input {
		return input
	}
	return input - cacheRead
}

func (r *Report) tokens() (in, out, read, write int) {
	for _, sr := range r.Scenarios {
		for _, t := range sr.Trials {
			in += t.InputTokens
			out += t.OutputTokens
			read += t.CacheRead
			write += t.CacheWrite
		}
	}
	return in, out, read, write
}

func (r *Report) afterFirstTokens() (input, cacheRead int) {
	for _, scenario := range r.Scenarios {
		for _, trial := range scenario.Trials {
			if len(trial.Inferences) <= 1 {
				continue
			}
			for _, inference := range trial.Inferences[1:] {
				input += inference.InputTokens
				cacheRead += inference.CacheRead
			}
		}
	}
	return input, cacheRead
}

// WriteJSON saves the report.
func (r *Report) WriteJSON(path string) error {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

// LoadReport reads a saved report, for compare.
func LoadReport(path string) (*Report, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &r, nil
}

// Render writes the human-facing summary.
func (r *Report) Render(w io.Writer) {
	fmt.Fprintf(w, "\n%s on %s — %d scenario(s), %d trial(s) each\n\n",
		r.Model, r.Environment, len(r.Scenarios), r.Trials)

	for _, sr := range r.Scenarios {
		mark := "PASS"
		if !sr.AllPassed {
			mark = "FAIL"
		}
		fmt.Fprintf(w, "  %-4s %-32s %s\n", mark, sr.Name, trialMarks(sr.Trials))
		for _, t := range sr.Trials {
			if t.Error != "" {
				fmt.Fprintf(w, "         trial %d did not run: %s\n", t.Trial, t.Error)
				continue
			}
			for _, c := range t.Checks {
				if c.Passed {
					continue
				}
				label := "check failed"
				if c.Optional {
					label = "observation"
				}
				fmt.Fprintf(w, "         trial %d %s: [%s] %s\n", t.Trial, label, c.Kind, c.Detail)
			}
		}
	}

	fmt.Fprintf(w, "\n  pass rate %.0f%% over all trials · %d/%d scenarios solid (every trial green)\n",
		r.PassRate*100, r.ScenariosSolid, len(r.Scenarios))
	fmt.Fprintf(w, "  %s\n\n", r.spend())
}

func (r *Report) spend() string {
	in, out, read, write := r.tokens()
	var toolCalls, executedCalls, modelCalls, modelFailures, ttftSamples, timedOutput int
	var modelLatencyMs, ttftMs, generationMs int64
	for _, sr := range r.Scenarios {
		for _, t := range sr.Trials {
			toolCalls += t.ToolCalls
			executedCalls += t.ExecutedCalls
			modelCalls += t.ModelCalls
			modelFailures += t.ModelFailures
			modelLatencyMs += t.ModelLatencyMs
			ttftSamples += t.TTFTSamples
			ttftMs += t.TTFTTotalMs
			generationMs += t.GenerationMs
			timedOutput += t.TimedOutputTokens
		}
	}
	cache := "no prompt-cache reads reported"
	if read > 0 || write > 0 {
		cache = fmt.Sprintf("cache hit %.1f%% (%d read / %d written)",
			r.CacheHitRate*100, read, write)
		cache += fmt.Sprintf(", %d uncached", r.UncachedInputTokens)
		if r.AfterFirstCacheHitRate > 0 {
			cache += fmt.Sprintf(", %.1f%% after first call", r.AfterFirstCacheHitRate*100)
		}
	}
	latency := "no model calls"
	if modelCalls > 0 {
		latency = fmt.Sprintf("%d model calls in %s (avg %s",
			modelCalls, (time.Duration(modelLatencyMs) * time.Millisecond).Round(time.Millisecond),
			(time.Duration(modelLatencyMs/int64(modelCalls)) * time.Millisecond).Round(time.Millisecond))
		if modelFailures > 0 {
			latency += fmt.Sprintf(", %d failed", modelFailures)
		}
		if ttftSamples > 0 {
			latency += fmt.Sprintf(", TTFT %s",
				(time.Duration(ttftMs/int64(ttftSamples)) * time.Millisecond).Round(time.Millisecond))
		}
		if generationMs > 0 {
			latency += fmt.Sprintf(", %.1f output tok/s",
				float64(timedOutput)/(float64(generationMs)/1000))
		}
		latency += ")"
	}
	toolSpend := fmt.Sprintf("%d model-issued tool calls", toolCalls)
	if executedCalls > 0 {
		toolSpend += fmt.Sprintf(" / %d executed", executedCalls)
	}
	return fmt.Sprintf("%d input + %d output tokens · %s · %s · %s",
		in, out, cache, toolSpend, latency)
}

func trialMarks(trials []TrialResult) string {
	var b strings.Builder
	for _, t := range trials {
		if t.Passed {
			b.WriteString("✓")
		} else {
			b.WriteString("✗")
		}
	}
	return b.String()
}

// Compare renders per-scenario pass-rate deltas between two runs — the
// question a prompt or grant change actually raises is "what regressed".
func Compare(w io.Writer, baseline, current *Report) {
	fmt.Fprintf(w, "\nbaseline %s  vs  current %s\n\n", baseline.Model, current.Model)

	base := map[string]ScenarioResult{}
	for _, sr := range baseline.Scenarios {
		base[sr.Name] = sr
	}
	cur := map[string]ScenarioResult{}
	names := map[string]bool{}
	for _, sr := range baseline.Scenarios {
		names[sr.Name] = true
	}
	for _, sr := range current.Scenarios {
		cur[sr.Name] = sr
		names[sr.Name] = true
	}
	ordered := make([]string, 0, len(names))
	for n := range names {
		ordered = append(ordered, n)
	}
	sort.Strings(ordered)

	for _, name := range ordered {
		b, hasB := base[name]
		c, hasC := cur[name]
		switch {
		case !hasB:
			fmt.Fprintf(w, "  %-32s new       %.0f%%\n", name, c.PassRate*100)
		case !hasC:
			fmt.Fprintf(w, "  %-32s removed\n", name)
		default:
			delta := (c.PassRate - b.PassRate) * 100
			sign := " "
			if delta > 0 {
				sign = "+"
			}
			fmt.Fprintf(w, "  %-32s %3.0f%% -> %3.0f%%  (%s%.0f pp)\n",
				name, b.PassRate*100, c.PassRate*100, sign, delta)
		}
	}
	fmt.Fprintf(w, "\n  overall %.0f%% -> %.0f%% · cache hit %.0f%% -> %.0f%% · after first %.0f%% -> %.0f%% · uncached %d -> %d\n\n",
		baseline.PassRate*100, current.PassRate*100,
		baseline.CacheHitRate*100, current.CacheHitRate*100,
		baseline.AfterFirstCacheHitRate*100, current.AfterFirstCacheHitRate*100,
		baseline.UncachedInputTokens, current.UncachedInputTokens)
}
