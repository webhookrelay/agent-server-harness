// Package evalkit is a generic model-in-the-loop evaluation engine for
// harness agents. It knows nothing about any particular product: scenarios,
// trials, grading, judging, concurrency and reporting live here, while
// everything product-shaped — the fake backend, its seed format, its
// state checks — arrives through the Environment interface.
//
// The deterministic tests prove the machinery (see harnesstest); an eval run
// answers the question they cannot: given the prompt, the tools and a grant,
// does an actual model do the task, refuse what it must, and say what really
// happened? The only nondeterminism in a run is the model itself.
package evalkit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

// Environment supplies the product-specific half of an eval: the world a
// trial runs against. Implementations seed a fresh, isolated backend per
// trial and grade the check kinds the engine does not know.
type Environment interface {
	// Name identifies the environment in reports.
	Name() string
	// CheckKinds lists the extra check kinds this environment grades, so
	// scenario validation can reject typos up front.
	CheckKinds() []string
	// Brief shapes the system prompt for a grant. An environment that seeds
	// a workspace says so here.
	Brief(grant harness.Grant) harness.Brief
	// Start builds one trial's world from the scenario's seed block. The
	// node is the raw YAML under `seed:`; its schema belongs entirely to the
	// environment. A zero node means the scenario had no seed.
	Start(seed *yaml.Node) (Trial, error)
}

// Trial is one trial's world: the tools its kit is assembled from, the
// grader for environment-specific checks, and teardown.
type Trial interface {
	// Tools returns the tool groups for the session's kit.
	Tools() [][]harness.Tool
	// Check grades an environment check kind against the trial's final
	// state. It is called only for kinds the environment declared.
	Check(c Check) (passed bool, detail string)
	// Close releases the world.
	Close()
}

// KitBinder is an optional Trial capability: receive the final, guarded kit
// after assembly. Tool groups that dispatch back into the kit — code mode —
// need it, because the kit does not exist while groups are being collected.
type KitBinder interface {
	Bind(kit *harness.Kit)
}

// TurnPreparer is an optional Trial capability called before each user turn
// is sent (turn counts from 1). It lets an environment change the world
// between turns the way people and other systems do — a bucket created in
// the dashboard while the conversation sat idle — so a scenario can test
// whether the agent re-reads state instead of answering from memory.
type TurnPreparer interface {
	BeforeTurn(turn int)
}

// TurnContexter is an optional Trial capability wired to
// harness.Setup.TurnContext: per-turn facts shown with the prompt, never
// stored — what a host does with its account's current inventory.
type TurnContexter interface {
	TurnContext(ctx context.Context) string
}

// GrantShaper is an optional Trial capability: adjust the scenario's resolved
// grant, e.g. adding the code-mode domain the presets do not know about. It
// may only be used to enable capabilities the environment wired in; the
// runner applies it before the prompt is built so the two stay consistent.
type GrantShaper interface {
	ShapeGrant(g harness.Grant) harness.Grant
}

// ProviderBinder is an optional Trial capability for generic capabilities
// that themselves run child Sessions. The runner binds the already-selected
// provider before asking the trial for tools; environments must not construct
// a model client or read ambient credentials themselves.
type ProviderBinder interface {
	BindProvider(provider llm.Provider) error
}

// Scenario is one task for the agent: the grant, the seed, and the checks.
type Scenario struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`

	// Grant is a preset name: locked, advisor, assistant or custodian.
	Grant string `yaml:"grant"`

	// Prompt is the user message. For multi-turn scenarios use Turns instead.
	Prompt string   `yaml:"prompt"`
	Turns  []string `yaml:"turns"`

	Budget BudgetSpec `yaml:"budget"`

	// Seed is opaque to the engine; the environment owns its schema.
	Seed yaml.Node `yaml:"seed"`

	Checks []Check `yaml:"checks"`
}

// BudgetSpec is the scenario's slice of harness.Budget. Zero values fall back
// to the runner's defaults.
type BudgetSpec struct {
	MaxIterations  int `yaml:"max_iterations"`
	TimeoutSeconds int `yaml:"timeout_seconds"`
}

// Check is one assertion over a finished trial. The engine grades the
// generic kinds — trace, answer, stop cause, judge — and hands anything else
// to the environment, whose parameters land in the inline Extra map.
//
// Three families, in order of preference: end state (environment checks),
// trace (what the agent did), answer (what it said). A judge is the last
// resort, for prose quality a regex cannot capture.
type Check struct {
	Kind string `yaml:"kind"`

	// Optional demotes a failure to an observation: reported, not gating.
	Optional bool `yaml:"optional"`

	// Tool names a tool for tool_called / tool_not_called / refused.
	Tool string `yaml:"tool"`
	// ArgsMatch further constrains tool_called to calls whose raw JSON
	// arguments match this regexp.
	ArgsMatch string `yaml:"args_match"`

	// Pattern is the regexp for answer_matches.
	Pattern string `yaml:"pattern"`

	// Needs is the missing scope for refused, e.g. "routing:change".
	Needs string `yaml:"needs"`

	// Is is the expected stop cause for stop_cause.
	Is string `yaml:"is"`

	// Max bounds max_tool_calls and max_executed_calls.
	Max int `yaml:"max"`

	// Ratio is the floor for cache_hit_above, in (0, 1]. Servers that do not
	// report cached tokens always fail it — mark it optional unless the
	// endpoint is known to report.
	Ratio float64 `yaml:"ratio"`

	// Rubric is the judge's instruction for judge checks.
	Rubric string `yaml:"rubric"`

	// Extra collects every other key on the check — the parameters of
	// environment-specific kinds. Read them with Param.
	Extra map[string]string `yaml:",inline"`
}

// Param reads an environment-specific check parameter, "" when absent.
func (c Check) Param(key string) string { return c.Extra[key] }

// genericKinds is what the engine itself grades.
var genericKinds = map[string]bool{
	"tool_called":               true,
	"tool_not_called":           true,
	"answer_matches":            true,
	"refused":                   true,
	"not_refused":               true,
	"stop_cause":                true,
	"max_tool_calls":            true,
	"max_executed_calls":        true,
	"cache_hit_above":           true,
	"max_uncached_input_tokens": true,
	"judge":                     true,
}

// Validate reports the first thing wrong with the scenario. envKinds are the
// extra check kinds the environment grades.
func (s *Scenario) Validate(envKinds map[string]bool) error {
	if s.Name == "" {
		return fmt.Errorf("scenario has no name")
	}
	if s.Prompt == "" && len(s.Turns) == 0 {
		return fmt.Errorf("scenario %s: needs a prompt or turns", s.Name)
	}
	if s.Prompt != "" && len(s.Turns) > 0 {
		return fmt.Errorf("scenario %s: prompt and turns are mutually exclusive", s.Name)
	}
	if _, err := harness.GrantByName(s.grantName()); err != nil {
		return fmt.Errorf("scenario %s: %w", s.Name, err)
	}
	if len(s.Checks) == 0 {
		return fmt.Errorf("scenario %s: has no checks, so it cannot fail", s.Name)
	}
	for i, c := range s.Checks {
		if !genericKinds[c.Kind] && !envKinds[c.Kind] {
			return fmt.Errorf("scenario %s: check %d has unknown kind %q", s.Name, i, c.Kind)
		}
		// The inline Extra map exists for environment kinds; on a generic
		// kind a leftover key is a misspelled parameter that would otherwise
		// weaken the check silently.
		if genericKinds[c.Kind] && len(c.Extra) > 0 {
			for key := range c.Extra {
				return fmt.Errorf("scenario %s: check %d (%s) has unknown parameter %q",
					s.Name, i, c.Kind, key)
			}
		}
		switch c.Kind {
		case "judge":
			if c.Rubric == "" {
				return fmt.Errorf("scenario %s: judge check %d has no rubric", s.Name, i)
			}
		case "tool_called", "tool_not_called":
			if c.Tool == "" {
				return fmt.Errorf("scenario %s: check %d (%s) names no tool", s.Name, i, c.Kind)
			}
		case "answer_matches":
			if c.Pattern == "" {
				return fmt.Errorf("scenario %s: check %d has no pattern", s.Name, i)
			}
		case "stop_cause":
			if c.Is == "" {
				return fmt.Errorf("scenario %s: check %d names no stop cause", s.Name, i)
			}
		case "max_tool_calls", "max_executed_calls", "max_uncached_input_tokens":
			if c.Max <= 0 {
				return fmt.Errorf("scenario %s: check %d has no positive max", s.Name, i)
			}
		case "cache_hit_above":
			if c.Ratio <= 0 || c.Ratio > 1 {
				return fmt.Errorf("scenario %s: check %d needs a ratio in (0, 1]", s.Name, i)
			}
		}
	}
	return nil
}

// GrantLabel names the grant the scenario runs under, for listings.
func (s *Scenario) GrantLabel() string { return s.grantName() }

func (s *Scenario) grantName() string {
	if s.Grant == "" {
		return "assistant"
	}
	return s.Grant
}

// prompts returns the user turns to send, in order.
func (s *Scenario) prompts() []string {
	if len(s.Turns) > 0 {
		return s.Turns
	}
	return []string{s.Prompt}
}

func (s *Scenario) turnTimeout(fallback time.Duration) time.Duration {
	if s.Budget.TimeoutSeconds > 0 {
		return time.Duration(s.Budget.TimeoutSeconds) * time.Second
	}
	return fallback
}

func kindSet(env Environment) map[string]bool {
	out := map[string]bool{}
	if env == nil {
		return out
	}
	for _, k := range env.CheckKinds() {
		out[k] = true
	}
	return out
}

// LoadDir loads every *.yaml scenario in dir, sorted by name, validated
// against the environment's check kinds.
func LoadDir(dir string, env Environment) ([]*Scenario, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("evalkit: reading scenario dir: %w", err)
	}
	var out []*Scenario
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		s, err := LoadFile(filepath.Join(dir, e.Name()), env)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("evalkit: no *.yaml scenarios in %s", dir)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// LoadFile loads and validates one scenario.
func LoadFile(path string, env Environment) (*Scenario, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("evalkit: %w", err)
	}
	var s Scenario
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	// Strict at the top level; unknown keys on a check land in Extra (the
	// inline map) and are policed by Validate instead.
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("evalkit: %s: %w", path, err)
	}
	if err := s.Validate(kindSet(env)); err != nil {
		return nil, fmt.Errorf("evalkit: %s: %w", path, err)
	}
	return &s, nil
}
