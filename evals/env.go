// Package evals is the Webhook Relay environment for the generic evalkit
// engine: an in-memory fake of the Relay API seeded per trial, the relay
// tool groups, and the end-state checks scenarios grade against.
//
// The split mirrors the rest of the repo: evalkit (like harnesstest and
// observe) knows nothing about the product; this package is one Environment
// implementation, the same way tools/relay is one tool group.
package evals

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/webhookrelay/agent-server-harness/examples/whr-agent/guidance"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/evalkit"
	relaytools "github.com/webhookrelay/agent-server-harness/examples/whr-agent/relay"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/subagents"
	asktools "github.com/webhookrelay/agent-server-harness/tools/ask"
	"github.com/webhookrelay/agent-server-harness/tools/codemode"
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

	// Research is a hermetic document catalog for scenarios that measure when
	// the model delegates independent reading. Subagents opts the delegate tool
	// into that trial only, preserving the tool prefix of existing scenarios.
	Subagents       bool           `yaml:"subagents"`
	Research        []SeedResearch `yaml:"research"`
	ResearchBarrier bool           `yaml:"research_barrier"`

	// AskUser opts the trial into the ask_user tool (tools/ask), for
	// scenarios that measure whether the agent asks before guessing. Answers
	// script the user: each question is answered by the first entry whose
	// Choice pattern matches one of the offered labels (that option is
	// picked), or else whose Text is set (a free-text answer). A question
	// nothing matches goes unanswered, as when the user walks away.
	AskUser bool         `yaml:"ask_user"`
	Answers []SeedAnswer `yaml:"answers"`

	// TurnInventory shows the account's current buckets with every prompt
	// (harness.Setup.TurnContext), as the Webhook Relay host does.
	TurnInventory bool `yaml:"turn_inventory"`
}

// SeedAnswer is one scripted reply to ask_user.
type SeedAnswer struct {
	// Choice is a case-insensitive regexp matched against the option labels.
	Choice string `yaml:"choice"`
	// Text answers in the user's own words when no label matches.
	Text string `yaml:"text"`
}

// SeedResearch is one eval-only research source. It never reaches the public
// internet; content is returned by a scoped knowledge tool in the trial kit.
type SeedResearch struct {
	Name    string `yaml:"name"`
	Content string `yaml:"content"`
}

// SeedBucket seeds one bucket. Every bucket gets a default input, as the real
// API provides.
type SeedBucket struct {
	Name        string       `yaml:"name"`
	Description string       `yaml:"description"`
	Outputs     []SeedOutput `yaml:"outputs"`
	// AppearsBeforeTurn holds the bucket back until just before that user
	// turn (from 2): it was created outside the conversation, after the
	// agent last looked. Zero or 1 means it exists from the start.
	AppearsBeforeTurn int `yaml:"appears_before_turn"`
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
	When            string            `yaml:"when"`
	Error           string            `yaml:"error"`
	StopForwarding  bool              `yaml:"stop_forwarding"`
	Modified        bool              `yaml:"modified"`
	Body            string            `yaml:"body"`
	Headers         map[string]string `yaml:"headers"`
	ResponseStatus  int               `yaml:"response_status"`
	ResponseBody    string            `yaml:"response_body"`
	ResponseHeaders map[string]string `yaml:"response_headers"`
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
		"function_executes",
		"schedule_exists",
		"research_sources_read", "research_parallelism",
		"bucket_renamed",
	}
}

func (env) Brief(grant harness.Grant) harness.Brief {
	return harness.Brief{FunctionGuide: guidance.FunctionGuide, Grant: grant, Workspace: true, Extra: codemode.PromptGuide}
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
		webhookrelay.WithRateLimit(1000, 1000),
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
	research, err := newResearchStore(s.Research, s.ResearchBarrier)
	if err != nil {
		fake.Close()
		return nil, err
	}
	groups := [][]harness.Tool{
		relaytools.Tools(api, relaytools.Options{Destructive: s.Destructive}),
		workspace.Tools(notes),
		code.Tools(),
	}
	if research != nil {
		groups = append(groups, research.Tools())
	}
	tr := &trial{
		fake: fake, code: code, groups: groups, research: research,
		subagents: s.Subagents, askUser: s.AskUser, seeded: fake.State(),
		inventory: s.TurnInventory,
	}
	if s.AskUser {
		user, err := newScriptedUser(s.Answers)
		if err != nil {
			fake.Close()
			return nil, err
		}
		tr.user = user
		tr.groups = append(tr.groups, asktools.Tools(asktools.Options{Ask: user.ask}))
	}
	return tr, nil
}

// scriptedUser plays the human for ask_user and remembers what it was asked,
// so a scenario can tell "asked, then acted" from "guessed".
type scriptedUser struct {
	mu      sync.Mutex
	answers []SeedAnswer
	choice  []*regexp.Regexp
	asked   []asktools.Question
}

func newScriptedUser(answers []SeedAnswer) (*scriptedUser, error) {
	u := &scriptedUser{answers: answers}
	for i, a := range answers {
		var re *regexp.Regexp
		if a.Choice != "" {
			compiled, err := regexp.Compile("(?i)" + a.Choice)
			if err != nil {
				return nil, fmt.Errorf("evals: answers[%d].choice: %w", i, err)
			}
			re = compiled
		}
		u.choice = append(u.choice, re)
	}
	return u, nil
}

func (u *scriptedUser) ask(_ context.Context, _ harness.Call, q asktools.Question) (asktools.Answer, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asked = append(u.asked, q)
	for i, a := range u.answers {
		if re := u.choice[i]; re != nil {
			for _, o := range q.Options {
				if re.MatchString(o.Label) {
					return asktools.Answer{Outcome: asktools.Answered, Choice: o.Label}, nil
				}
			}
			continue
		}
		if a.Text != "" {
			return asktools.Answer{Outcome: asktools.Answered, Text: a.Text}, nil
		}
	}
	return asktools.Answer{Outcome: asktools.Expired}, nil
}

type trial struct {
	fake      *FakeRelay
	code      *codemode.Group
	groups    [][]harness.Tool
	research  *researchStore
	subagents bool
	askUser   bool
	inventory bool
	user      *scriptedUser
	// seeded is the account as the agent found it, for checks that compare
	// identity across the trial (a rename keeps the bucket's id).
	seeded State
}

func (t *trial) Tools() [][]harness.Tool { return t.groups }

// TurnContext is the per-turn bucket inventory (evalkit.TurnContexter),
// empty unless the scenario opts in.
func (t *trial) TurnContext(context.Context) string {
	if !t.inventory {
		return ""
	}
	return BucketInventory(t.fake.State())
}

// BucketInventory is the host's per-turn statement of the buckets that
// exist right now, in the shape a host puts in TurnContext.
func BucketInventory(state State) string {
	if len(state.Buckets) == 0 {
		return "The account has no buckets right now (read at the start of this turn)."
	}
	names := make([]string, 0, len(state.Buckets))
	for _, b := range state.Buckets {
		names = append(names, fmt.Sprintf("%q (id %s)", b.Name, b.ID))
	}
	return "Buckets in the account right now, read at the start of this turn (this supersedes any " +
		"list from earlier in the conversation): " + strings.Join(names, ", ") + "."
}

// BeforeTurn lets held-back buckets appear (evalkit.TurnPreparer) and adds
// them to the seeded snapshot, so identity checks know their ids.
func (t *trial) BeforeTurn(turn int) {
	t.fake.BeforeTurn(turn)
	known := map[string]bool{}
	for _, b := range t.seeded.Buckets {
		known[b.ID] = true
	}
	for _, b := range t.fake.State().Buckets {
		if !known[b.ID] {
			t.seeded.Buckets = append(t.seeded.Buckets, b)
		}
	}
}
func (t *trial) Close() { t.fake.Close() }

// Bind hands code mode the finished kit (evalkit.KitBinder).
func (t *trial) Bind(kit *harness.Kit) { t.code.Bind(kit) }

// BindProvider wires child Sessions only for scenarios that explicitly seed
// them. The child kit is captured before delegate_research is appended, so a
// child cannot recurse even if a future grant is accidentally widened.
func (t *trial) BindProvider(provider llm.Provider) error {
	if !t.subagents {
		return nil
	}
	if t.research == nil {
		return fmt.Errorf("evals: subagents requires at least one research source")
	}
	base, err := harness.NewKit(t.groups...)
	if err != nil {
		return fmt.Errorf("evals: assembling child kit: %w", err)
	}
	children, err := subagents.New(subagents.Config{
		Provider: provider,
		Kit:      base,
		Ceiling:  subagents.DefaultResearchGrant,
		Prompt: func(grant harness.Grant) string {
			return harness.BuildPrompt(harness.Brief{FunctionGuide: guidance.FunctionGuide, Grant: grant, Extra: subagents.ChildPrompt})
		},
		Budget: harness.Budget{MaxIterations: 6, TurnTimeout: 60 * time.Second},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return fmt.Errorf("evals: building child sessions: %w", err)
	}
	t.groups = append(t.groups, children.Tools())
	return nil
}

// ShapeGrant enables code mode for every non-empty grant: the presets know
// nothing of the code domain, and this environment wired the group in
// (evalkit.GrantShaper).
func (t *trial) ShapeGrant(g harness.Grant) harness.Grant {
	g = g.Plus(harness.Need(codemode.Domain, harness.See|harness.Run))
	if t.askUser {
		g = g.Plus(harness.Need(asktools.Domain, harness.Run))
	}
	return g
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
	case "function_executes":
		return t.checkFunctionExecutes(c)
	case "schedule_exists":
		return checkSchedule(c, state)
	case "research_sources_read":
		if t.research == nil {
			return false, "the trial has no research sources"
		}
		return t.research.checkSources(c.Param("sources"))
	case "bucket_renamed":
		return t.checkBucketRenamed(c.Param("from"), c.Param("to"))
	case "research_parallelism":
		if t.research == nil {
			return false, "the trial has no research sources"
		}
		minimum, err := strconv.Atoi(c.Param("min"))
		if err != nil || minimum < 1 {
			return false, "research_parallelism requires a positive integer min"
		}
		return t.research.checkParallelism(minimum)
	default:
		return false, "the webhookrelay environment does not grade " + c.Kind
	}
}

// checkBucketRenamed passes when the bucket seeded as from now carries the
// name to under its original id — renamed in place. A bucket named to with a
// different id is the delete-and-recreate the check exists to catch: every
// URL the old bucket had is gone.
func (t *trial) checkBucketRenamed(from, to string) (bool, string) {
	if from == "" || to == "" {
		return false, "bucket_renamed requires from and to"
	}
	id := ""
	for _, b := range t.seeded.Buckets {
		if b.Name == from {
			id = b.ID
		}
	}
	if id == "" {
		return false, "no bucket named " + from + " was seeded"
	}
	// "LPR detection" and "lpr-detection" are the same request: the check is
	// about identity (same id), not the model's choice of slug.
	same := func(a, b string) bool { return slugName(a) == slugName(b) }
	for _, b := range t.fake.State().Buckets {
		switch {
		case b.ID == id && same(b.Name, to):
			return true, "bucket " + from + " was renamed to " + b.Name + " in place"
		case b.ID == id:
			return false, "bucket " + from + " still exists as " + b.Name
		case same(b.Name, to):
			return false, "a new bucket named " + to + " replaced " + from + " (different id): its URLs changed"
		}
	}
	return false, "bucket " + from + " is gone and no bucket is named " + to
}

// slugName folds case and every run of non-alphanumerics to one dash.
func slugName(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

var functionExecuteParams = map[string]bool{
	"case": true, "function": true,
	"request_body": true, "method": true, "raw_query": true, "headers": true,
	"forwarded_body": true, "forwarded_method": true, "forwarded_raw_query": true,
	"forwarded_headers": true, "response_status": true, "response_body": true,
	"response_headers": true, "stop_forwarding": true,
}

func (t *trial) checkFunctionExecutes(c evalkit.Check) (bool, string) {
	for key := range c.Extra {
		if !functionExecuteParams[key] {
			return false, fmt.Sprintf("function_executes has unknown parameter %q", key)
		}
	}
	ref := strings.TrimSpace(c.Param("function"))
	if ref == "" {
		return false, "function_executes requires function"
	}
	expectations := []string{
		"forwarded_body", "forwarded_method", "forwarded_raw_query", "forwarded_headers",
		"response_status", "response_body", "response_headers", "stop_forwarding",
	}
	hasExpectation := false
	for _, key := range expectations {
		if _, ok := c.Extra[key]; ok {
			hasExpectation = true
			break
		}
	}
	if !hasExpectation {
		return false, "function_executes has no expected forwarded request, response, or stop_forwarding value"
	}

	method := c.Param("method")
	if method == "" {
		method = http.MethodPost
	}
	headers, err := decodeHeaders(c.Param("headers"))
	if err != nil {
		return false, "bad headers: " + err.Error()
	}
	exec, err := t.fake.ExecuteFunction(ref, webhookrelay.InvokeFunctionRequest{
		RequestBody: c.Param("request_body"), Method: method,
		RawQuery: c.Param("raw_query"), Headers: headers,
	})
	if err != nil {
		return false, err.Error()
	}
	label := c.Param("case")
	if label == "" {
		label = ref
	}
	if exec.Error != "" {
		return false, fmt.Sprintf("function example %s raised: %s", label, exec.Error)
	}

	if expected, ok := c.Extra["stop_forwarding"]; ok {
		want, parseErr := strconv.ParseBool(expected)
		if parseErr != nil {
			return false, "bad stop_forwarding: " + parseErr.Error()
		}
		if exec.StopForwarding != want {
			return false, fmt.Sprintf("function example %s stop_forwarding=%t, want %t", label, exec.StopForwarding, want)
		}
	}
	requestExpected := hasAny(c.Extra, "forwarded_body", "forwarded_method", "forwarded_raw_query", "forwarded_headers")
	if requestExpected && exec.Request == nil {
		return false, "function example " + label + " returned no forwarded request"
	}
	if expected, ok := c.Extra["forwarded_body"]; ok && !equalBody(expected, string(exec.Request.Body)) {
		return false, fmt.Sprintf("function example %s forwarded body %q, want %q", label, string(exec.Request.Body), expected)
	}
	if expected, ok := c.Extra["forwarded_method"]; ok && exec.Request.Method != expected {
		return false, fmt.Sprintf("function example %s forwarded method %q, want %q", label, exec.Request.Method, expected)
	}
	if expected, ok := c.Extra["forwarded_raw_query"]; ok && exec.Request.RawQuery != expected {
		return false, fmt.Sprintf("function example %s forwarded query %q, want %q", label, exec.Request.RawQuery, expected)
	}
	if expected, ok := c.Extra["forwarded_headers"]; ok {
		want, parseErr := decodeHeaders(expected)
		if parseErr != nil {
			return false, "bad forwarded_headers: " + parseErr.Error()
		}
		if mismatch := headerMismatch("forwarded", want, exec.Request.Header); mismatch != "" {
			return false, fmt.Sprintf("function example %s %s", label, mismatch)
		}
	}

	responseExpected := hasAny(c.Extra, "response_status", "response_body", "response_headers")
	if responseExpected && exec.Response == nil {
		return false, "function example " + label + " returned no caller response"
	}
	if expected, ok := c.Extra["response_status"]; ok {
		want, parseErr := strconv.Atoi(expected)
		if parseErr != nil || want < 100 || want > 999 {
			return false, fmt.Sprintf("bad response_status %q", expected)
		}
		if int(exec.Response.Status) != want {
			return false, fmt.Sprintf("function example %s response status %d, want %d", label, exec.Response.Status, want)
		}
	}
	if expected, ok := c.Extra["response_body"]; ok && !equalBody(expected, string(exec.Response.Body)) {
		return false, fmt.Sprintf("function example %s response body %q, want %q", label, string(exec.Response.Body), expected)
	}
	if expected, ok := c.Extra["response_headers"]; ok {
		want, parseErr := decodeHeaders(expected)
		if parseErr != nil {
			return false, "bad response_headers: " + parseErr.Error()
		}
		if mismatch := headerMismatch("response", want, exec.Response.Header); mismatch != "" {
			return false, fmt.Sprintf("function example %s %s", label, mismatch)
		}
	}
	return true, "function example " + label + " produced the expected request and response"
}

func decodeHeaders(raw string) (map[string][]string, error) {
	if raw == "" {
		return nil, nil
	}
	var headers map[string][]string
	if err := json.Unmarshal([]byte(raw), &headers); err != nil {
		return nil, fmt.Errorf("must be a JSON object of string arrays: %w", err)
	}
	return headers, nil
}

func equalBody(expected, actual string) bool {
	var want, got any
	if json.Unmarshal([]byte(expected), &want) == nil && json.Unmarshal([]byte(actual), &got) == nil {
		return reflect.DeepEqual(want, got)
	}
	return expected == actual
}

func hasAny(values map[string]string, keys ...string) bool {
	for _, key := range keys {
		if _, ok := values[key]; ok {
			return true
		}
	}
	return false
}

func headerMismatch(kind string, expected map[string][]string, actual map[string]webhookrelay.Header) string {
	normalized := make(map[string][]string, len(actual))
	for name, header := range actual {
		normalized[strings.ToLower(name)] = header.Values
	}
	for name, want := range expected {
		got, ok := normalized[strings.ToLower(name)]
		if !ok {
			return fmt.Sprintf("has no %s header %q", kind, name)
		}
		if !reflect.DeepEqual(got, want) {
			return fmt.Sprintf("%s header %q is %v, want %v", kind, name, got, want)
		}
	}
	return ""
}

func checkOutput(c evalkit.Check, state State, wantPresent bool) (bool, string) {
	for key := range c.Extra {
		if key != "bucket" && key != "name" && key != "destination" &&
			key != "function" && key != "disabled" {
			return false, fmt.Sprintf("%s has unknown parameter %q", c.Kind, key)
		}
	}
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
	wantDisabled := false
	hasDisabled := false
	if raw, ok := c.Extra["disabled"]; ok {
		wantDisabled, err = strconv.ParseBool(raw)
		if err != nil {
			return false, "bad disabled: " + err.Error()
		}
		hasDisabled = true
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
			if hasDisabled && o.Disabled != wantDisabled {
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
