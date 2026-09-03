// Package cli is the thin command-line front end for the Webhook Relay agent.
//
// It owns terminal concerns and nothing else: flags, environment lookups,
// reading files with the operator's own permissions, and rendering an event
// stream. Everything about what the agent *is* lives in the whragent package
// next door. A backend embedding the agent copies that; it does not copy this.
package cli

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
	whragent "github.com/webhookrelay/agent-server-harness/examples/whr-agent"
	"github.com/webhookrelay/agent-server-harness/examples/whr-agent/relay"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/llm/anthropicprov"
	"github.com/webhookrelay/agent-server-harness/llm/openaiprov"
	"github.com/webhookrelay/agent-server-harness/playbooks"
	"github.com/webhookrelay/agent-server-harness/sessionstore"
	knowledgetools "github.com/webhookrelay/agent-server-harness/tools/knowledge"
)

const usage = `relayagent — the Webhook Relay agent

Usage:
  relayagent <command> [flags] [arguments]

Commands:
  ask <prompt>   Answer one prompt and exit
  chat           Talk to the agent, one message per line
  serve          Serve the agent over HTTP with an SSE event stream
  sessions       List stored conversations, and show one
  tools          Show what the agent can do, and what each grant permits
  playbooks      Show the loaded playbooks
  check          Verify credentials, playbooks and API connectivity

Grants, from least to most powerful:
  advisor     look and answer; changes nothing
  assistant   configure routing, write and test functions; deletes nothing
  custodian   everything, including deletion

Account credentials (one of these):
  RELAY_KEY + RELAY_SECRET   a Webhook Relay key pair
  RELAY_API_KEY              a single Webhook Relay API token
                             both from my.webhookrelay.com/tokens

Model — Anthropic by default, any OpenAI-compatible endpoint with -base-url:
  ANTHROPIC_API_KEY  used when no -base-url is given
  LLM_BASE_URL       default for -base-url, e.g. http://100.89.187.17/v1
  LLM_MODEL          default for -model
  LLM_TOKEN          bearer token for that endpoint
                     EVAL_LLM_* is accepted for all three, so "source .env"
                     is enough to point the CLI at the lab endpoint

Optional:
  EXA_API_KEY        without it, web search and research are not offered at all
  PLAYBOOKS_DIR      a checkout of github.com/webhookrelay/skills
  RELAYAGENT_DB      default for -db, the SQLite file conversations resume from

Run "relayagent <command> -h" for a command's flags.

Examples:
  relayagent ask "which of my buckets have failing deliveries?"
  relayagent chat -grant assistant -playbooks ../skills
  relayagent chat -db relay.db                  # conversation survives a restart
  relayagent chat -db relay.db -resume          # pick the last one back up
  relayagent chat -base-url http://100.89.187.17/v1 -model qwen3.8-flash-next
  relayagent ask -file order.json "write a function turning this into a Slack message"
  relayagent tools -grant advisor
  relayagent serve -addr :8099
`

// Main runs the CLI and returns a process exit code.
func Main(argv []string) int {
	if len(argv) < 1 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}

	command, args := argv[0], argv[1:]

	var err error
	switch command {
	case "ask":
		err = runAsk(args)
	case "chat":
		err = runChat(args)
	case "serve":
		err = runServe(args)
	case "sessions":
		err = runSessions(args)
	case "tools":
		err = runTools(args)
	case "playbooks":
		err = runPlaybooks(args)
	case "check":
		err = runCheck(args)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "relayagent: unknown command %q\n\n%s", command, usage)
		return 2
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "relayagent: %v\n", err)
		return 1
	}
	return 0
}

// options are the flags every command shares.
type options struct {
	grant       string
	model       string
	effort      string
	playbooks   string
	files       fileList
	destructive bool
	connections bool
	codeMode    bool
	verbose     bool
	steps       int
	timeout     time.Duration
	contextSize int
	identity    string
	baseURL     string
	db          string
	session     string
	resume      bool
}

func (o *options) bind(fs *flag.FlagSet) {
	fs.StringVar(&o.grant, "grant", "assistant", "what the session may do: advisor, assistant or custodian")
	fs.StringVar(&o.model, "model", envOr("claude-opus-5", "LLM_MODEL", "EVAL_LLM_MODEL"), "model id")
	fs.StringVar(&o.baseURL, "base-url", envOr("", "LLM_BASE_URL", "EVAL_LLM_BASE_URL"),
		"OpenAI-compatible API root, e.g. http://host/v1; empty uses Anthropic")
	fs.StringVar(&o.effort, "effort", "", "reasoning `effort`; empty uses the provider's own default. "+
		"The accepted values are the endpoint's, not ours — Anthropic takes low/medium/high/xhigh/max, "+
		"a self-hosted server takes whatever it was built with")
	fs.StringVar(&o.playbooks, "playbooks", os.Getenv("PLAYBOOKS_DIR"), "path to a playbooks (skills) checkout")
	fs.Var(&o.files, "file", "seed a local file into the agent's workspace as `path[:as]` (repeatable)")
	fs.BoolVar(&o.destructive, "destructive", false, "register the deleting tools (still needs -grant custodian)")
	fs.BoolVar(&o.connections, "connections", false, "offer the cloud tools: AWS/GCP/Azure connections and the queue, topic, storage, email and chat routes built on them")
	fs.BoolVar(&o.codeMode, "code", false, "offer code_execute: one JS program running many tool calls, for questions that correlate a lot of state")
	fs.BoolVar(&o.verbose, "v", false, "log every tool call to stderr")
	fs.IntVar(&o.steps, "steps", 24, "maximum model round trips per turn")
	fs.DurationVar(&o.timeout, "timeout", 5*time.Minute, "wall-clock limit for one turn")
	fs.IntVar(&o.contextSize, "context-window", 200_000, "model context window in tokens for compaction; 0 disables")
	fs.StringVar(&o.identity, "identity", "", "trusted identity.md/soul.md file loaded by the host")
	fs.StringVar(&o.db, "db", os.Getenv("RELAYAGENT_DB"), "SQLite `file` conversations are stored in; empty keeps them in memory")
	fs.StringVar(&o.session, "session", "", "conversation `id` to resume; needs -db")
	fs.BoolVar(&o.resume, "resume", false, "resume the most recent conversation in -db")
}

// fileList collects repeated -file flags.
type fileList []string

func (f *fileList) String() string { return strings.Join(*f, ",") }
func (f *fileList) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// host is one assembled agent plus the pieces the CLI itself needs to render.
type host struct {
	*whragent.Agent
	store     *sessionstore.Store
	sessionID string
	logger    *slog.Logger
	console   *consoleWriter
	options   *options
}

// build assembles the agent from flags and environment. This is where a real
// backend would differ most: it would take the Webhook Relay key from the
// authenticated caller rather than from the process environment, and its
// database handle from its own pool.
func (o *options) build() (*host, error) {
	return o.buildWith(nil)
}

// buildWith reuses the process-scoped documentation cache, which the HTTP host
// needs when it rebuilds a per-request agent.
func (o *options) buildWith(knowledge *knowledgetools.Catalog) (*host, error) {
	grant, err := harness.GrantByName(o.grant)
	if err != nil {
		return nil, err
	}

	logLevel := slog.LevelWarn
	if o.verbose {
		logLevel = slog.LevelInfo
	}
	// The logger and the chat renderer write to the same terminal, and the
	// renderer parks a spinner on the current line. Routing log output through
	// the renderer lets it erase that line first; without it a warning lands
	// mid-spinner and both are unreadable.
	console := newConsoleWriter(os.Stderr)
	logger := slog.New(slog.NewTextHandler(console, &slog.HandlerOptions{Level: logLevel}))

	// Which conversation this is comes first, so a contradictory pair of flags
	// is reported as such rather than behind whatever else happens to be unset.
	store, sessionID, err := o.conversation()
	if err != nil {
		return nil, err
	}

	// Playbooks load from disk here, once. After this the agent performs no
	// filesystem operation at all: it has no tool that could.
	guides := playbooks.NewSet()
	if o.playbooks != "" {
		if guides, err = playbooks.Load(o.playbooks); err != nil {
			return nil, fmt.Errorf("loading playbooks: %w", err)
		}
	}
	identity := ""
	if o.identity != "" {
		body, readErr := os.ReadFile(o.identity)
		if readErr != nil {
			return nil, fmt.Errorf("loading identity: %w", readErr)
		}
		identity = string(body)
	}

	// Likewise for -file: the CLI reads it with the operator's own permissions
	// and hands over the contents. The agent cannot open a file.
	files := map[string]string{}
	for _, spec := range o.files {
		name, content, err := readSeed(spec)
		if err != nil {
			return nil, err
		}
		files[name] = content
	}

	api, err := relayClient()
	if err != nil {
		return nil, err
	}
	provider, err := o.provider()
	if err != nil {
		return nil, err
	}

	agent, err := whragent.New(whragent.Config{
		API:           api,
		Provider:      provider,
		Grant:         grant,
		Destructive:   o.destructive,
		Connections:   o.connections,
		CodeMode:      o.codeMode,
		Playbooks:     guides,
		Identity:      identity,
		ExaAPIKey:     os.Getenv("EXA_API_KEY"),
		Knowledge:     knowledge,
		Files:         files,
		Store:         store,
		Logger:        logger,
		Budget:        harness.Budget{MaxIterations: o.steps, TurnTimeout: o.timeout},
		ContextTokens: o.contextSize,
		ToolTimeout:   o.timeout,
		ChildBudget:   harness.Budget{MaxIterations: min(o.steps, 8)},
	})
	if err != nil {
		return nil, err
	}
	return &host{
		Agent: agent, store: store, sessionID: sessionID,
		logger: logger, console: console, options: o,
	}, nil
}

// conversation opens the store and works out which conversation to continue.
// Resuming without a store would silently start a fresh one, so it is refused
// rather than quietly ignored.
func (o *options) conversation() (*sessionstore.Store, string, error) {
	if o.db == "" {
		if o.session != "" || o.resume {
			return nil, "", errors.New(
				"-session and -resume need -db: without a database there is nothing to resume from")
		}
		return nil, "", nil
	}
	store, err := whragent.OpenSQLite(o.db)
	if err != nil {
		return nil, "", err
	}
	if o.session != "" && o.resume {
		return nil, "", errors.New("pass either -session or -resume, not both")
	}
	if o.resume {
		recent, err := store.Sessions(context.Background(), 1, 0)
		if err != nil {
			return nil, "", fmt.Errorf("reading %s: %w", o.db, err)
		}
		if len(recent) == 0 {
			return nil, "", fmt.Errorf("%s holds no conversations yet", o.db)
		}
		return store, recent[0].ID, nil
	}
	return store, o.session, nil
}

// relayClient builds the tenant-scoped Webhook Relay client. This is the only
// thing binding the agent to an account, and in a real backend it would come
// from the authenticated caller rather than the process environment.
//
// Both credential forms the product issues are accepted: a key/secret pair,
// and a single API token. A half-set pair is an error rather than a silent
// fall-through to the token, because the resulting 401 mid-conversation is a
// far worse way to find out.
func relayClient() (*webhookrelay.API, error) {
	opts := []webhookrelay.Option{
		webhookrelay.WithUserAgent("relayagent/1.0"),
		webhookrelay.WithHTTPClient(&http.Client{Timeout: relay.DefaultHTTPTimeout}),
	}
	key, secret := os.Getenv("RELAY_KEY"), os.Getenv("RELAY_SECRET")
	switch {
	case key != "" && secret != "":
		api, err := webhookrelay.New(key, secret, opts...)
		if err != nil {
			return nil, fmt.Errorf("building the Webhook Relay client: %w", err)
		}
		return api, nil
	case key != "" || secret != "":
		return nil, errors.New(
			"RELAY_KEY and RELAY_SECRET must both be set — one on its own cannot authenticate")
	case os.Getenv("RELAY_API_KEY") != "":
		api, err := webhookrelay.NewWithAPIKey(os.Getenv("RELAY_API_KEY"), opts...)
		if err != nil {
			return nil, fmt.Errorf("building the Webhook Relay client: %w", err)
		}
		return api, nil
	}
	return nil, errors.New("no Webhook Relay credentials: set RELAY_KEY and RELAY_SECRET, " +
		"or RELAY_API_KEY — both come from https://my.webhookrelay.com/tokens")
}

// provider picks the inference boundary. A base URL means an OpenAI-compatible
// endpoint — a local or self-hosted model — and its absence means Anthropic.
// Selecting on a URL rather than a -provider name keeps the two in step: there
// is no way to name one and configure the other.
//
// Reasoning effort is deliberately not defaulted across both. The names are
// each server's own — a vLLM deployment rejected "high" outright, offering
// xhigh, medium and low — so an unset -effort is forwarded as unset and the
// endpoint applies whatever it considers normal. Only the Anthropic path keeps
// a default, because there the vocabulary is known.
func (o *options) provider() (llm.Provider, error) {
	if o.baseURL == "" {
		effort := o.effort
		if effort == "" {
			effort = "high"
		}
		return anthropicprov.New(anthropicprov.Config{
			Model: o.model, Effort: effort, Timeout: o.timeout, ContextTokens: o.contextSize,
		}), nil
	}
	if o.model == "" {
		return nil, errors.New("-base-url needs -model (or LLM_MODEL): the endpoint routes by model name")
	}
	return openaiprov.New(openaiprov.Config{
		BaseURL:         o.baseURL,
		APIKey:          envOr("", "LLM_TOKEN", "EVAL_LLM_TOKEN"),
		Model:           o.model,
		ReasoningEffort: o.effort,
		ContextTokens:   o.contextSize,
		Timeout:         o.timeout,
	}), nil
}

// envOr returns the first environment variable that is set. The EVAL_LLM_*
// names are accepted so `source .env` — the lab endpoint the evals already use
// — is enough to point the CLI at a local model.
func envOr(fallback string, names ...string) string {
	for _, name := range names {
		if value := os.Getenv(name); value != "" {
			return value
		}
	}
	return fallback
}

// readSeed reads a -file spec, "path" or "path:as", and returns the name the
// agent will see along with the contents.
func readSeed(spec string) (string, string, error) {
	local, as := spec, ""
	if i := strings.LastIndex(spec, ":"); i > 1 && !strings.Contains(spec[i+1:], string(filepath.Separator)) {
		local, as = spec[:i], spec[i+1:]
	}
	if as == "" {
		as = path.Join("files", filepath.Base(local))
	}
	body, err := os.ReadFile(local)
	if err != nil {
		return "", "", fmt.Errorf("reading %s: %w", local, err)
	}
	return as, string(body), nil
}

// readAll is a small helper for commands that accept a prompt on stdin.
func readAll(r io.Reader) (string, error) {
	b, err := io.ReadAll(r)
	return strings.TrimSpace(string(b)), err
}
