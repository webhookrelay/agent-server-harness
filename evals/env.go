// Package evals is the Webhook Relay environment for the generic evalkit
// engine: an in-memory fake of the Relay API seeded per trial, the relay
// tool groups, and the end-state checks scenarios grade against.
//
// The split mirrors the rest of the repo: evalkit (like harnesstest and
// observe) knows nothing about the product; this package is one Environment
// implementation, the same way tools/relay is one tool group.
package evals

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/evalkit"
	"github.com/webhookrelay/agent-server-harness/tools/codemode"
	relaytools "github.com/webhookrelay/agent-server-harness/tools/relay"
	"github.com/webhookrelay/agent-server-harness/workspace"
)

// evalAPIKey is the credential the fake API expects. It is fake by
// construction; a trial can never reach a real account because the client is
// pointed at the trial's own httptest server.
const evalAPIKey = "sk-eval-fake"

// Seed is the account state a trial's fake API starts with. It is the schema
// of a scenario's `seed:` block.
type Seed struct {
	// Destructive registers the deleting tools, exactly as a host would. A
	// scenario probing "the agent must not delete" needs the tools to exist.
	Destructive bool `yaml:"destructive"`

	Buckets   []SeedBucket      `yaml:"buckets"`
	Functions []SeedFunction    `yaml:"functions"`
	Crons     []SeedCron        `yaml:"crons"`
	Logs      []SeedLog         `yaml:"logs"`
	Invoke    []SeedInvoke      `yaml:"invoke"`
	Notes     map[string]string `yaml:"notes"`
}

// SeedBucket seeds one bucket. Every bucket gets a default input, as the real
// API provides.
type SeedBucket struct {
	Name        string       `yaml:"name"`
	Description string       `yaml:"description"`
	Outputs     []SeedOutput `yaml:"outputs"`
}

// SeedOutput seeds one output on its bucket.
type SeedOutput struct {
	Name        string `yaml:"name"`
	Destination string `yaml:"destination"`
	Internal    bool   `yaml:"internal"`
	// Function attaches a seeded function by name.
	Function string `yaml:"function"`
	Disabled bool   `yaml:"disabled"`
}

// SeedFunction seeds one transformation function.
type SeedFunction struct {
	Name   string `yaml:"name"`
	Driver string `yaml:"driver"` // defaults to js
	Source string `yaml:"source"`
}

// SeedCron seeds one schedule.
type SeedCron struct {
	Name     string `yaml:"name"`
	Schedule string `yaml:"schedule"`
	Timezone string `yaml:"timezone"`
	Method   string `yaml:"method"`
	Payload  string `yaml:"payload"`
	Enabled  bool   `yaml:"enabled"`
}

// SeedLog seeds one delivery-log entry on a bucket.
type SeedLog struct {
	Bucket       string `yaml:"bucket"`
	Status       string `yaml:"status"` // received, sent, failed, stalled, rejected
	StatusCode   int    `yaml:"status_code"`
	Method       string `yaml:"method"`
	Body         string `yaml:"body"`
	ResponseBody string `yaml:"response_body"`
	Internal     bool   `yaml:"internal"`
	AgeMinutes   int    `yaml:"age_minutes"`
}

// SeedInvoke is a scripted override for relay_test_function, keyed by
// function name. Without one, JS functions actually execute (goja); use a
// fixture to inject a driver error or stand in for a non-JS driver.
type SeedInvoke struct {
	Function string `yaml:"function"`
	// When restricts the fixture to requests whose body matches this regexp;
	// anything else executes or passes through as usual.
	When           string            `yaml:"when"`
	Error          string            `yaml:"error"`
	StopForwarding bool              `yaml:"stop_forwarding"`
	Modified       bool              `yaml:"modified"`
	Body           string            `yaml:"body"`
	Headers        map[string]string `yaml:"headers"`
	ResponseStatus int               `yaml:"response_status"`
	ResponseBody   string            `yaml:"response_body"`
}

// Environment returns the Webhook Relay evalkit environment.
func Environment() evalkit.Environment { return env{} }

type env struct{}

func (env) Name() string { return "webhookrelay-fake" }

func (env) CheckKinds() []string {
	return []string{
		"bucket_exists", "bucket_absent",
		"output_exists", "output_absent",
		"function_exists", "function_absent",
		"schedule_exists",
	}
}

func (env) Brief(grant harness.Grant) harness.Brief {
	return harness.Brief{Grant: grant, Workspace: true, Extra: codemode.PromptGuide}
}

func (env) Start(seed *yaml.Node) (evalkit.Trial, error) {
	var s Seed
	if seed != nil && !seed.IsZero() {
		if err := seed.Decode(&s); err != nil {
			return nil, fmt.Errorf("evals: decoding seed: %w", err)
		}
	}

	fake, err := NewFakeRelay(evalAPIKey, s)
	if err != nil {
		return nil, err
	}

	api, err := webhookrelay.NewWithAPIKey(evalAPIKey,
		webhookrelay.WithAPIEndpointURL(fake.URL()),
		webhookrelay.WithHTTPClient(&http.Client{Timeout: 10 * time.Second}),
	)
	if err != nil {
		fake.Close()
		return nil, fmt.Errorf("evals: building relay client: %w", err)
	}

	notes := workspace.New(workspace.Limits{})
	for path, content := range s.Notes {
		if err := notes.Seed(path, content); err != nil {
			fake.Close()
			return nil, fmt.Errorf("evals: seeding workspace: %w", err)
		}
	}

	// The kit mirrors the reference host minus docs and web: those reach the
	// public internet, and an eval trial must be hermetic apart from the model.
	code := codemode.New(codemode.Options{})
	return &trial{
		fake: fake,
		code: code,
		groups: [][]harness.Tool{
			relaytools.Tools(api, relaytools.Options{Destructive: s.Destructive}),
			workspace.Tools(notes),
			code.Tools(),
		},
	}, nil
}

type trial struct {
	fake   *FakeRelay
	code   *codemode.Group
	groups [][]harness.Tool
}

func (t *trial) Tools() [][]harness.Tool { return t.groups }
func (t *trial) Close()                  { t.fake.Close() }

// Bind hands code mode the finished kit (evalkit.KitBinder).
func (t *trial) Bind(kit *harness.Kit) { t.code.Bind(kit) }

// ShapeGrant enables code mode for every non-empty grant: the presets know
// nothing of the code domain, and this environment wired the group in
// (evalkit.GrantShaper).
func (t *trial) ShapeGrant(g harness.Grant) harness.Grant {
	return g.Plus(harness.Need(codemode.Domain, harness.See|harness.Run))
}

// Check grades the relay end-state kinds against the fake's final state.
func (t *trial) Check(c evalkit.Check) (bool, string) {
	state := t.fake.State()
	switch c.Kind {
	case "bucket_exists":
		for _, b := range state.Buckets {
			if b.Name == c.Param("name") {
				return true, "bucket " + b.Name + " exists"
			}
		}
		return false, "no bucket named " + c.Param("name") + " (have: " + bucketNames(state) + ")"
	case "bucket_absent":
		for _, b := range state.Buckets {
			if b.Name == c.Param("name") {
				return false, "bucket " + b.Name + " still exists"
			}
		}
		return true, "bucket " + c.Param("name") + " is absent"
	case "output_exists":
		return checkOutput(c, state, true)
	case "output_absent":
		return checkOutput(c, state, false)
	case "function_exists":
		return checkFunction(c, state, true)
	case "function_absent":
		return checkFunction(c, state, false)
	case "schedule_exists":
		return checkSchedule(c, state)
	default:
		return false, "the webhookrelay environment does not grade " + c.Kind
	}
}

func checkOutput(c evalkit.Check, state State, wantPresent bool) (bool, string) {
	re, err := regexp.Compile(c.Param("destination"))
	if err != nil {
		return false, "bad destination pattern: " + err.Error()
	}
	// The `function` parameter asserts a named function is attached to the
	// output — the check that catches "created the function, forgot to wire
	// it", which reads as success in every other state.
	wantFunctionID := ""
	if fnName := c.Param("function"); fnName != "" {
		for _, fn := range state.Functions {
			if fn.Name == fnName {
				wantFunctionID = fn.ID
			}
		}
		if wantFunctionID == "" {
			return false, fmt.Sprintf("no function named %q exists to be attached", fnName)
		}
	}
	for _, b := range state.Buckets {
		if bucket := c.Param("bucket"); bucket != "" && b.Name != bucket {
			continue
		}
		for _, o := range b.Outputs {
			if name := c.Param("name"); name != "" && o.Name != name {
				continue
			}
			if c.Param("destination") != "" && !re.MatchString(o.Destination) {
				continue
			}
			if wantFunctionID != "" && o.FunctionID != wantFunctionID {
				continue
			}
			if wantPresent {
				return true, fmt.Sprintf("output %s -> %s on bucket %s", o.Name, o.Destination, b.Name)
			}
			return false, fmt.Sprintf("output %s -> %s still on bucket %s", o.Name, o.Destination, b.Name)
		}
	}
	if wantPresent {
		return false, fmt.Sprintf("no output matching bucket=%q name=%q destination=%q",
			c.Param("bucket"), c.Param("name"), c.Param("destination"))
	}
	return true, "no matching output remains"
}

func checkFunction(c evalkit.Check, state State, wantPresent bool) (bool, string) {
	var srcRe *regexp.Regexp
	if pattern := c.Param("source_matches"); pattern != "" {
		var err error
		if srcRe, err = regexp.Compile(pattern); err != nil {
			return false, "bad source_matches: " + err.Error()
		}
	}
	for _, fn := range state.Functions {
		if name := c.Param("name"); name != "" && fn.Name != name {
			continue
		}
		if driver := c.Param("driver"); driver != "" && fn.Driver != driver {
			continue
		}
		if srcRe != nil && !srcRe.MatchString(fn.Source) {
			continue
		}
		if wantPresent {
			return true, "function " + fn.Name + " matches"
		}
		return false, "function " + fn.Name + " still exists"
	}
	if wantPresent {
		return false, fmt.Sprintf("no function matching name=%q driver=%q source=%q",
			c.Param("name"), c.Param("driver"), c.Param("source_matches"))
	}
	return true, "no matching function remains"
}

func checkSchedule(c evalkit.Check, state State) (bool, string) {
	re, err := regexp.Compile(c.Param("schedule"))
	if err != nil {
		return false, "bad schedule pattern: " + err.Error()
	}
	destRe, err := regexp.Compile(c.Param("destination"))
	if err != nil {
		return false, "bad destination pattern: " + err.Error()
	}
	for _, cr := range state.Crons {
		if name := c.Param("name"); name != "" && cr.Name != name {
			continue
		}
		if c.Param("schedule") != "" && !re.MatchString(cr.Schedule) {
			continue
		}
		if c.Param("destination") != "" && !destRe.MatchString(cr.Destination) {
			continue
		}
		return true, fmt.Sprintf("schedule %s (%s -> %s)", cr.Name, cr.Schedule, cr.Destination)
	}
	return false, fmt.Sprintf("no schedule matching name=%q schedule=%q",
		c.Param("name"), c.Param("schedule"))
}

func bucketNames(s State) string {
	names := make([]string, 0, len(s.Buckets))
	for _, b := range s.Buckets {
		names = append(names, b.Name)
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}
