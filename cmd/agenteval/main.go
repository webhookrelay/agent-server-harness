// Command agenteval runs the model-in-the-loop evaluation suite.
//
// The engine (scenarios, trials, grading, judging, concurrency, reporting)
// is the generic evalkit package; this command wires it to the Webhook Relay
// environment from evals — an in-memory fake account per trial. Nothing an
// eval run does can touch a real account: the credential and the API are both
// fabricated per trial, and the model endpoint is the only network dependency.
//
// The deterministic tests (go test ./...) stay the gate for CI. This command
// answers the question those tests cannot: given the prompt, the tools and a
// grant, does an actual model do the task, refuse what it must, and say what
// really happened? Scores are rates, not booleans; run more trials when a
// number matters.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/evalkit"
	"github.com/webhookrelay/agent-server-harness/evals"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/llm/openaiprov"
	"github.com/webhookrelay/agent-server-harness/observe"
)

const usage = `agenteval — model-in-the-loop evaluation for harness agents

Usage:
  agenteval run  [flags]           Run scenarios against a model
  agenteval list [flags]           List scenarios without running anything
  agenteval compare old.json new.json   Show per-scenario pass-rate deltas

Flags for run:
  -base-url URL    OpenAI-compatible API root (or EVAL_LLM_BASE_URL)
  -model NAME      model id (or EVAL_LLM_MODEL)
  -token KEY       bearer token (or EVAL_LLM_TOKEN)
  -effort LEVEL    optional reasoning effort: none, low, medium or high
  -thinking-tokens N optional vLLM reasoning-token cap
  -scenarios DIR   scenario directory (default evals/scenarios)
  -filter SUBSTR   only scenarios whose name contains SUBSTR
  -trials N        trials per scenario (default 1; use 3+ when a number matters)
  -concurrency N   trials in flight at once (default 8)
  -steps N         default per-turn iteration cap (default 16)
  -timeout D       per-turn wall clock (default 5m)
  -judge-model M   separate judge model id (default: same as -model)
  -skip-judge      do not run model-graded checks (they must be optional)
  -out FILE        write the JSON report here (default eval-report.json)
  -metrics ADDR    serve Prometheus metrics on ADDR (e.g. :9090) for the run
  -v               stream tool calls to stderr as they happen

Example:
  agenteval run -base-url http://100.89.187.17/v1 -model qwen3.8-flash-next \
    -token $EVAL_LLM_TOKEN -trials 3
`

func main() {
	args := os.Args[1:]
	command := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}

	var err error
	switch command {
	case "run":
		err = runEvals(args)
	case "list":
		err = listScenarios(args)
	case "compare":
		err = compareReports(args)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "agenteval: unknown command %q\n\n%s", command, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "agenteval: %v\n", err)
		os.Exit(1)
	}
}

type options struct {
	baseURL        string
	model          string
	token          string
	effort         string
	thinkingTokens int
	scenarios      string
	filter         string
	trials         int
	concurrency    int
	steps          int
	timeout        time.Duration
	judgeModel     string
	skipJudge      bool
	out            string
	metrics        string
	verbose        bool
}

func (o *options) bind(fs *flag.FlagSet) {
	fs.StringVar(&o.baseURL, "base-url", os.Getenv("EVAL_LLM_BASE_URL"), "OpenAI-compatible API root")
	fs.StringVar(&o.model, "model", os.Getenv("EVAL_LLM_MODEL"), "model id")
	fs.StringVar(&o.token, "token", os.Getenv("EVAL_LLM_TOKEN"), "bearer token")
	fs.StringVar(&o.effort, "effort", os.Getenv("EVAL_LLM_EFFORT"), "optional reasoning effort")
	fs.IntVar(&o.thinkingTokens, "thinking-tokens", 0, "optional vLLM reasoning-token cap")
	fs.StringVar(&o.scenarios, "scenarios", defaultScenarioDir(), "scenario directory")
	fs.StringVar(&o.filter, "filter", "", "only scenarios whose name contains this")
	fs.IntVar(&o.trials, "trials", 1, "trials per scenario")
	fs.IntVar(&o.concurrency, "concurrency", 8, "trials in flight at once")
	fs.IntVar(&o.steps, "steps", 16, "default per-turn iteration cap")
	fs.DurationVar(&o.timeout, "timeout", 5*time.Minute, "per-turn wall clock")
	fs.StringVar(&o.judgeModel, "judge-model", "", "judge model id (defaults to -model)")
	fs.BoolVar(&o.skipJudge, "skip-judge", false, "skip model-graded checks; non-optional judge checks fail")
	fs.StringVar(&o.out, "out", "eval-report.json", "JSON report path")
	fs.StringVar(&o.metrics, "metrics", "", "serve Prometheus metrics on this address during the run")
	fs.BoolVar(&o.verbose, "v", false, "stream tool calls to stderr")
}

// defaultScenarioDir finds evals/scenarios relative to the working directory,
// so the command works from the repo root without flags.
func defaultScenarioDir() string {
	for _, dir := range []string{"evals/scenarios", "scenarios"} {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir
		}
	}
	return "evals/scenarios"
}

func loadFiltered(dir, filter string) ([]*evalkit.Scenario, error) {
	scenarios, err := evalkit.LoadDir(dir, evals.Environment())
	if err != nil {
		return nil, err
	}
	if filter == "" {
		return scenarios, nil
	}
	var out []*evalkit.Scenario
	for _, s := range scenarios {
		if strings.Contains(s.Name, filter) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no scenario name contains %q", filter)
	}
	return out, nil
}

func runEvals(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var o options
	o.bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.baseURL == "" || o.model == "" {
		return fmt.Errorf("a model endpoint is required: -base-url and -model (or EVAL_LLM_BASE_URL / EVAL_LLM_MODEL)")
	}
	if o.effort != "" && o.effort != "none" && o.effort != "low" &&
		o.effort != "medium" && o.effort != "high" {
		return fmt.Errorf("-effort must be none, low, medium or high")
	}
	if o.thinkingTokens < 0 {
		return fmt.Errorf("-thinking-tokens cannot be negative")
	}

	scenarios, err := loadFiltered(o.scenarios, o.filter)
	if err != nil {
		return err
	}

	provider := openaiprov.New(openaiprov.Config{
		BaseURL: o.baseURL, APIKey: o.token, Model: o.model,
		ReasoningEffort: o.effort, ThinkingTokenBudget: o.thinkingTokens,
	})
	var judge llm.Provider = provider
	if o.skipJudge {
		judge = nil
	} else if o.judgeModel != "" && o.judgeModel != o.model {
		judge = openaiprov.New(openaiprov.Config{
			BaseURL: o.baseURL, APIKey: o.token, Model: o.judgeModel,
			ReasoningEffort: o.effort, ThinkingTokenBudget: o.thinkingTokens,
		})
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := evalkit.Config{
		Provider:      provider,
		Environment:   evals.Environment(),
		Judge:         judge,
		Trials:        o.trials,
		Concurrency:   o.concurrency,
		TurnTimeout:   o.timeout,
		MaxIterations: o.steps,
	}
	cfg.OnEvent = progress(o.verbose)

	if o.metrics != "" {
		reg := prometheus.NewRegistry()
		m, err := observe.NewPrometheus(reg, "agenteval")
		if err != nil {
			return err
		}
		cfg.Metrics = m
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
		go func() {
			if err := http.ListenAndServe(o.metrics, mux); err != nil {
				fmt.Fprintf(os.Stderr, "metrics server: %v\n", err)
			}
		}()
		fmt.Fprintf(os.Stderr, "metrics on http://%s/metrics\n", o.metrics)
	}

	fmt.Fprintf(os.Stderr, "running %d scenario(s) x %d trial(s), %d in flight, against %s\n",
		len(scenarios), o.trials, o.concurrency, provider.Name())

	report, runErr := evalkit.Run(ctx, cfg, scenarios)
	report.Render(os.Stdout)

	if o.out != "" {
		if err := report.WriteJSON(o.out); err != nil {
			return fmt.Errorf("writing report: %w", err)
		}
		fmt.Fprintf(os.Stderr, "report written to %s\n", o.out)
	}
	if runErr != nil {
		return fmt.Errorf("run ended early: %w", runErr)
	}
	// A red suite is a red exit: this is what lets a script gate on evals.
	for _, sr := range report.Scenarios {
		if !sr.AllPassed {
			return fmt.Errorf("%d/%d scenarios solid", report.ScenariosSolid, len(report.Scenarios))
		}
	}
	return nil
}

// progress reports scenario/trial lifecycle to stderr; -v adds every tool
// call. Trials run concurrently, so lines interleave but stay labelled.
func progress(verbose bool) func(scenario string, trial int, ev harness.Event) {
	var mu sync.Mutex
	seen := map[string]bool{}
	return func(scenario string, trial int, ev harness.Event) {
		mu.Lock()
		defer mu.Unlock()
		key := fmt.Sprintf("%s/%d", scenario, trial)
		if !seen[key] {
			seen[key] = true
			fmt.Fprintf(os.Stderr, "· %s trial %d\n", scenario, trial)
		}
		if !verbose {
			return
		}
		prefix := scenario
		if len(prefix) > 24 {
			prefix = prefix[:24]
		}
		switch ev.Type {
		case harness.EventToolCall:
			fmt.Fprintf(os.Stderr, "    [%s/%d] -> %s %s\n", prefix, trial, ev.Tool, clip(string(ev.Input), 100))
		case harness.EventToolResult:
			fmt.Fprintf(os.Stderr, "    [%s/%d] <- %s\n", prefix, trial, ev.Summary)
		case harness.EventRefused:
			fmt.Fprintf(os.Stderr, "    [%s/%d] REFUSED %s (needs %s)\n", prefix, trial, ev.Tool, ev.Needs)
		case harness.EventDone:
			fmt.Fprintf(os.Stderr, "    [%s/%d] done: %s\n", prefix, trial, ev.Reason)
		}
	}
}

func listScenarios(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	var o options
	o.bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	scenarios, err := loadFiltered(o.scenarios, o.filter)
	if err != nil {
		return err
	}
	for _, s := range scenarios {
		fmt.Printf("%-32s %-10s %2d check(s)  %s\n",
			s.Name, s.GrantLabel(), len(s.Checks), s.Description)
	}
	return nil
}

func compareReports(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("compare needs exactly two report files")
	}
	baseline, err := evalkit.LoadReport(args[0])
	if err != nil {
		return err
	}
	current, err := evalkit.LoadReport(filepath.Clean(args[1]))
	if err != nil {
		return err
	}
	evalkit.Compare(os.Stdout, baseline, current)
	return nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
