// Command relayagent runs the Webhook Relay agent from a terminal, and serves
// it over HTTP.
//
// It is also the reference host: everything it does — build a tenant-scoped
// client, assemble a kit, start a session, stream events — is what an embedding
// backend does, in the same order.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/llm/anthropicprov"
	"github.com/webhookrelay/agent-server-harness/playbooks"
	"github.com/webhookrelay/agent-server-harness/subagents"
	docstools "github.com/webhookrelay/agent-server-harness/tools/docs"
	knowledgetools "github.com/webhookrelay/agent-server-harness/tools/knowledge"
	relaytools "github.com/webhookrelay/agent-server-harness/tools/relay"
	webtools "github.com/webhookrelay/agent-server-harness/tools/web"
	"github.com/webhookrelay/agent-server-harness/workspace"
)

const usage = `relayagent — the Webhook Relay agent

Usage:
  relayagent <command> [flags] [arguments]

Commands:
  ask <prompt>   Answer one prompt and exit
  chat           Talk to the agent, one message per line
  serve          Serve the agent over HTTP with an SSE event stream
  tools          Show what the agent can do, and what each grant permits
  playbooks      Show the loaded playbooks
  check          Verify credentials, playbooks and API connectivity

Grants, from least to most powerful:
  advisor     look and answer; changes nothing
  assistant   configure routing, write and test functions; deletes nothing
  custodian   everything, including deletion

Environment:
  RELAY_API_KEY      required — a Webhook Relay API key (my.webhookrelay.com/tokens)
  ANTHROPIC_API_KEY  required unless an "ant auth login" profile is present
  EXA_API_KEY        optional — without it, web search and research are not offered at all
  PLAYBOOKS_DIR      optional — a checkout of github.com/webhookrelay/skills

Run "relayagent <command> -h" for a command's flags.

Examples:
  relayagent ask "which of my buckets have failing deliveries?"
  relayagent chat -grant assistant -playbooks ../skills
  relayagent ask -file order.json "write a function turning this into a Slack message"
  relayagent tools -grant advisor
  relayagent serve -addr :8099
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	command := os.Args[1]
	args := os.Args[2:]

	var err error
	switch command {
	case "ask":
		err = runAsk(args)
	case "chat":
		err = runChat(args)
	case "serve":
		err = runServe(args)
	case "tools":
		err = runTools(args)
	case "playbooks":
		err = runPlaybooks(args)
	case "check":
		err = runCheck(args)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "relayagent: unknown command %q\n\n%s", command, usage)
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "relayagent: %v\n", err)
		os.Exit(1)
	}
}

// options are the flags every command shares.
type options struct {
	grant       string
	model       string
	effort      string
	playbooks   string
	files       fileList
	destructive bool
	verbose     bool
	steps       int
	timeout     time.Duration
	contextSize int
	identity    string
}

func (o *options) bind(fs *flag.FlagSet) {
	fs.StringVar(&o.grant, "grant", "assistant", "what the session may do: advisor, assistant or custodian")
	fs.StringVar(&o.model, "model", "claude-opus-5", "model id")
	fs.StringVar(&o.effort, "effort", "high", "reasoning effort: low, medium, high, xhigh or max")
	fs.StringVar(&o.playbooks, "playbooks", os.Getenv("PLAYBOOKS_DIR"), "path to a playbooks (skills) checkout")
	fs.Var(&o.files, "file", "seed a local file into the agent's workspace as `path[:as]` (repeatable)")
	fs.BoolVar(&o.destructive, "destructive", false, "register the deleting tools (still needs -grant custodian)")
	fs.BoolVar(&o.verbose, "v", false, "log every tool call to stderr")
	fs.IntVar(&o.steps, "steps", 24, "maximum model round trips per turn")
	fs.DurationVar(&o.timeout, "timeout", 5*time.Minute, "wall-clock limit for one turn")
	fs.IntVar(&o.contextSize, "context-window", 200_000, "model context window in tokens for compaction; 0 disables")
	fs.StringVar(&o.identity, "identity", "", "trusted identity.md/soul.md file loaded by the host")
}

// fileList collects repeated -file flags.
type fileList []string

func (f *fileList) String() string { return strings.Join(*f, ",") }
func (f *fileList) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// agent is everything one session needs, assembled once.
type agent struct {
	provider    llm.Provider
	kit         *harness.Kit
	grant       harness.Grant
	prompt      string
	notes       *workspace.Workspace
	guides      *playbooks.Set
	logger      *slog.Logger
	budget      harness.Budget
	contextSize int
	knowledge   *knowledgetools.Catalog
}

// build assembles the agent. This is the function to copy when embedding: the
// order is deliberate, and the Webhook Relay client is built last so it is
// obvious that the account key is the only thing binding the agent to a tenant.
func build(o *options) (*agent, error) {
	return buildWithKnowledge(o, nil)
}

// buildWithKnowledge lets the HTTP host rebuild tenant/session-scoped pieces
// while retaining the process-scoped, bounded documentation cache.
func buildWithKnowledge(o *options, knowledge *knowledgetools.Catalog) (*agent, error) {
	grant, err := harness.GrantByName(o.grant)
	if err != nil {
		return nil, err
	}

	logLevel := slog.LevelWarn
	if o.verbose {
		logLevel = slog.LevelInfo
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel}))

	// Playbooks load once, from disk, right here. After this the agent performs
	// no filesystem operation at all: it has no tool that could.
	set := playbooks.NewSet()
	if o.playbooks != "" {
		set, err = playbooks.Load(o.playbooks)
		if err != nil {
			return nil, fmt.Errorf("loading playbooks: %w", err)
		}
	}
	identity := "You are Webhook Relay's product agent. Use the webhookrelay knowledge " +
		"source for current product information and link only to pages you have read."
	if o.identity != "" {
		body, readErr := os.ReadFile(o.identity)
		if readErr != nil {
			return nil, fmt.Errorf("loading identity: %w", readErr)
		}
		identity = string(body)
	}

	// Likewise for -file. The CLI reads the file with the operator's own
	// permissions and hands the contents to the agent. The agent cannot open a
	// file; it can only read what it was given.
	notes := workspace.New(workspace.Limits{})
	for _, spec := range o.files {
		if err := seedFile(notes, spec); err != nil {
			return nil, err
		}
	}

	apiKey := os.Getenv("RELAY_API_KEY")
	if apiKey == "" {
		return nil, errors.New("RELAY_API_KEY is not set — create one at https://my.webhookrelay.com/tokens")
	}
	api, err := webhookrelay.NewWithAPIKey(apiKey,
		webhookrelay.WithUserAgent("relayagent/1.0"),
		webhookrelay.WithHTTPClient(&http.Client{Timeout: relaytools.DefaultHTTPTimeout}),
	)
	if err != nil {
		return nil, fmt.Errorf("building the Webhook Relay client: %w", err)
	}
	if knowledge == nil {
		knowledge, err = knowledgetools.New(knowledgetools.Options{Sources: []knowledgetools.Source{{
			Name: "webhookrelay", IndexURL: "https://webhookrelay.com/llms.txt",
		}}})
		if err != nil {
			return nil, fmt.Errorf("building the knowledge catalog: %w", err)
		}
	}

	provider := anthropicprov.New(anthropicprov.Config{
		Model: o.model, Effort: o.effort, Timeout: o.timeout,
	})
	baseKit, err := harness.NewKit(
		relaytools.Tools(api, relaytools.Options{Destructive: o.destructive}),
		docstools.Tools(docstools.Options{}),
		knowledge.Tools(),
		webtools.Tools(webtools.Options{ExaAPIKey: os.Getenv("EXA_API_KEY")}),
		workspace.Tools(notes),
		set.Tools(),
	)
	if err != nil {
		return nil, fmt.Errorf("assembling the child tool kit: %w", err)
	}

	spill := workspace.NewOutputSpill(notes)
	toolTimeout := o.timeout
	if toolTimeout <= 0 || toolTimeout > 2*time.Minute {
		toolTimeout = 2 * time.Minute
	}
	var compact *harness.CompactPolicy
	if o.contextSize > 0 {
		compact = &harness.CompactPolicy{ContextTokens: o.contextSize}
	}
	guards := []harness.Guard{
		harness.LimitDuration(toolTimeout),
		harness.LimitOutput(48<<10, spill.Save),
		harness.Record(func(_ context.Context, t harness.Trace) {
			logger.Info("tool call",
				"tool", t.Tool, "needs", t.Needs.String(), "grant", t.Grant,
				"refused", t.Refused, "failed", t.Failed,
				"ms", t.Duration.Milliseconds(), "result", t.Summary)
		}),
	}
	baseKit = baseKit.Guarded(guards...)
	childSteps := o.steps
	if childSteps <= 0 || childSteps > 8 {
		childSteps = 8
	}
	children, err := subagents.New(subagents.Config{
		Provider: provider,
		Kit:      baseKit,
		Ceiling:  subagents.DefaultResearchGrant,
		Prompt: func(childGrant harness.Grant) string {
			return harness.BuildPrompt(harness.Brief{
				Grant: childGrant, Playbooks: set.Refs(), Identity: identity,
				Extra: subagents.ChildPrompt,
			})
		},
		Budget: harness.Budget{
			MaxIterations: childSteps,
			MaxTokens:     100_000,
			TurnTimeout:   toolTimeout,
		},
		Logger:  logger,
		Compact: compact,
	})
	if err != nil {
		return nil, fmt.Errorf("assembling sub-agents: %w", err)
	}
	kit, err := harness.NewKit(baseKit.Tools(), children.Tools())
	if err != nil {
		return nil, fmt.Errorf("assembling the parent tool kit: %w", err)
	}
	kit = kit.Guarded(guards...)

	return &agent{
		provider: provider,
		kit:      kit,
		grant:    grant,
		prompt: harness.BuildPrompt(harness.Brief{
			Grant:     grant,
			Playbooks: set.Refs(),
			Workspace: true,
			Identity:  identity,
		}),
		notes:  notes,
		guides: set,
		logger: logger,
		budget: harness.Budget{
			MaxIterations: o.steps,
			TurnTimeout:   o.timeout,
		},
		contextSize: o.contextSize,
		knowledge:   knowledge,
	}, nil
}

func (a *agent) setup() harness.Setup {
	var compact *harness.CompactPolicy
	if a.contextSize > 0 {
		compact = &harness.CompactPolicy{ContextTokens: a.contextSize}
	}
	return harness.Setup{
		Provider: a.provider,
		Kit:      a.kit,
		Grant:    a.grant,
		Prompt:   a.prompt,
		Logger:   a.logger,
		Compact:  compact,
	}
}

// seedFile reads a local file and puts it in the agent's workspace. The spec is
// "path" or "path:as", where "as" is the name the agent will see.
func seedFile(notes *workspace.Workspace, spec string) error {
	local, as := spec, ""
	if i := strings.LastIndex(spec, ":"); i > 1 && !strings.Contains(spec[i+1:], string(filepath.Separator)) {
		local, as = spec[:i], spec[i+1:]
	}
	if as == "" {
		as = path.Join("files", filepath.Base(local))
	}

	body, err := os.ReadFile(local)
	if err != nil {
		return fmt.Errorf("reading %s: %w", local, err)
	}
	if err := notes.Seed(as, string(body)); err != nil {
		return fmt.Errorf("adding %s to the workspace: %w", local, err)
	}
	return nil
}

// readAll is a small helper for commands that accept a prompt on stdin.
func readAll(r io.Reader) (string, error) {
	b, err := io.ReadAll(r)
	return strings.TrimSpace(string(b)), err
}
