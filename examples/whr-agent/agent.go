// Package whragent assembles the Webhook Relay agent from the harness.
//
// This is an example, and the thing worth copying: it is the whole of what an
// embedding backend does. Build a tenant-scoped Webhook Relay client, assemble
// a kit from the capability groups the product needs, decide a grant, install
// guards, start a session. Nothing in the harness knows about Webhook Relay —
// the product knowledge lives here, in the relay and docs tool groups beside
// this file, and in the prompt.
//
//	agent, err := whragent.New(whragent.Config{
//		API:      api,                 // the caller's tenant-scoped client
//		Provider: anthropicprov.New(anthropicprov.Config{Model: "claude-opus-5"}),
//		Grant:    harness.Assistant,
//		Store:    store,               // optional: durable history and resume
//	})
//	conv, err := agent.Start(ctx, sessionID)
//	defer conv.Close()
//	conv.Send("which of my buckets have failing deliveries?")
//	for event := range conv.Events() { ... }
//
// The account key is the only thing binding an agent to a tenant, and it
// reaches the tools through the client closure rather than any parameter a
// model could supply. Two agents for two customers are two Config values.
package whragent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/webhookrelay/agent-server-harness/examples/whr-agent/guidance"
	"log/slog"
	"time"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/examples/whr-agent/docs"
	"github.com/webhookrelay/agent-server-harness/examples/whr-agent/relay"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/playbooks"
	"github.com/webhookrelay/agent-server-harness/sessionstore"
	"github.com/webhookrelay/agent-server-harness/subagents"
	"github.com/webhookrelay/agent-server-harness/tools/codemode"
	knowledgetools "github.com/webhookrelay/agent-server-harness/tools/knowledge"
	webtools "github.com/webhookrelay/agent-server-harness/tools/web"
	"github.com/webhookrelay/agent-server-harness/workspace"
)

// DefaultIdentity is the trusted preamble when a host supplies none. A host
// with its own product voice replaces it; nothing here reads it from disk,
// because an identity loaded from somewhere the agent can write would not be
// trusted at all.
const DefaultIdentity = "You are Webhook Relay's product agent. Use the webhookrelay " +
	"knowledge source for current product information and link only to pages you have read."

// Config is everything one agent needs. Every capability is a value the host
// constructed: there is no environment lookup and no global state, so a
// backend can hold one of these per customer.
type Config struct {
	// API is the Webhook Relay client, already scoped to one account. This is
	// the tenancy boundary; the agent has no way to reach another account.
	API *webhookrelay.API
	// Provider is the inference boundary. Required.
	Provider llm.Provider
	// Grant is what this agent may do. Zero means Assistant — look, configure
	// routing, write and test functions, delete nothing.
	Grant harness.Grant

	// Destructive registers the deleting tools. A second, independent lock: the
	// host decides whether the tool exists, the grant decides whether this
	// session may call it.
	Destructive bool

	// Connections registers the cloud tools: stored AWS/GCP/Azure credentials,
	// and the queue, topic, storage, email and chat routes built on them.
	//
	// Opting in grants the connections domain, because the presets predate it
	// — see CodeMode for the same reasoning. It grants see and change, not
	// drop: deleting a connection breaks every route built on it, so that
	// stays behind Destructive and a custodian grant, like every other delete.
	Connections bool

	// CodeMode registers code_execute and code_docs: one JavaScript program
	// running many tool calls, instead of one call per turn.
	//
	// Opt-in on purpose. It is the only way the agent runs code in this
	// process, and the carve-out is narrow — goja with no host bindings but
	// the kit itself, so every in-program call still passes the grant check
	// and the guard chain. The calling convention changes; the authority does
	// not.
	//
	// It earns its place on questions that correlate a lot of state: "which
	// functions is nothing using" reads 130 buckets and 100 functions to
	// return one short list. As tool calls that is a context window of JSON
	// paged through the model; as a program it is one result.
	CodeMode bool

	// Playbooks are the runtime guides that teach the agent to drive the
	// product, loaded by the host from a checkout of webhookrelay/skills. Nil
	// is fine; the agent then works from its prompt and the documentation.
	Playbooks *playbooks.Set
	// Identity is the trusted preamble. Empty means DefaultIdentity.
	Identity string
	// ExaAPIKey enables web search and research. Without it those tools are not
	// registered at all, rather than registered and failing.
	ExaAPIKey string
	// Knowledge is the cached documentation catalog. It is process-scoped and
	// safe to share across tenants — it holds public pages, not customer data —
	// so a server builds one and passes it to every agent. Nil builds one.
	Knowledge *knowledgetools.Catalog
	// Files seeds the agent's workspace with content the host already holds:
	// an uploaded payload, a sample the user pasted. The agent cannot open a
	// file; it can only read what it was given.
	Files map[string]string

	// Store makes the conversation durable: history survives a restart, prompts
	// are admitted idempotently, and tool calls and inference telemetry are
	// recorded. Nil keeps everything in memory.
	Store *sessionstore.Store

	Logger *slog.Logger
	// Budget bounds one turn. Zero fields take the defaults below.
	Budget harness.Budget
	// ContextTokens is the model's context window, which the harness will not
	// guess. Zero disables compaction.
	ContextTokens int
	// ToolTimeout bounds one tool call. Zero means two minutes.
	ToolTimeout time.Duration
	// ChildBudget bounds one research sub-agent. Zero fields take defaults.
	ChildBudget harness.Budget
}

// Agent is an assembled Webhook Relay agent. It is safe to start many
// conversations from one Agent; each gets its own Session and isolated
// workspace.
type Agent struct {
	api         *webhookrelay.API
	provider    llm.Provider
	kit         *harness.Kit
	grant       harness.Grant
	prompt      string
	notes       *workspace.Workspace
	guides      *playbooks.Set
	knowledge   *knowledgetools.Catalog
	identity    string
	exaAPIKey   string
	destructive bool
	connections bool
	codeMode    bool
	toolTimeout time.Duration
	childBudget harness.Budget
	logger      *slog.Logger
	budget      harness.Budget
	compact     *harness.CompactPolicy
	store       *sessionstore.Store
}

// New assembles the agent. The order below is the order an embedding backend
// works in, and it is deliberate: capabilities first, then the sub-agent group
// that runs against a strictly narrower copy of them, then the parent kit.
func New(cfg Config) (*Agent, error) {
	if cfg.API == nil {
		return nil, errors.New("whragent: Config.API is required — build a client for one account")
	}
	if cfg.Provider == nil {
		return nil, errors.New("whragent: Config.Provider is required")
	}

	grant := cfg.Grant
	// Only an omitted zero-value Grant{} defaults to Assistant; an explicit
	// harness.Locked (or named empty grant) stays locked and fails closed.
	if grant.Empty() && grant.Label() == "unnamed" {
		grant = harness.Assistant
	}
	if cfg.Connections && !grant.Empty() {
		// Mirror the session grant's authority level into the connections
		// domain so opting in never escalates a read-only Advisor into a
		// writer or an Assistant into a deleter.
		var mask harness.Access
		if grant.Permits(harness.Need(harness.DomainRouting, harness.See)) {
			mask |= harness.See
		}
		if grant.Permits(harness.Need(harness.DomainRouting, harness.Change)) {
			mask |= harness.Change
		}
		if cfg.Destructive && grant.Permits(harness.Need(harness.DomainRouting, harness.Drop)) {
			mask |= harness.Drop
		}
		if mask != 0 {
			grant = grant.Plus(harness.Need(relay.DomainConnections, mask))
		}
	}
	if cfg.CodeMode && !grant.Empty() {
		// The presets predate the code domain and do not mention it, so a kit
		// carrying code_execute under an unwidened grant would register the
		// tool and never show it (invariant 4). Opting in is the host saying
		// this session may run programs; what those programs can reach is
		// still the session grant, unchanged.
		grant = grant.Plus(harness.Need(codemode.Domain, harness.See|harness.Run))
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	guides := cfg.Playbooks
	if guides == nil {
		guides = playbooks.NewSet()
	}
	identity := cfg.Identity
	if identity == "" {
		identity = DefaultIdentity
	}
	knowledge := cfg.Knowledge
	if knowledge == nil {
		var err error
		knowledge, err = knowledgetools.New(knowledgetools.Options{Sources: []knowledgetools.Source{{
			Name: "webhookrelay", IndexURL: "https://webhookrelay.com/llms.txt",
		}}})
		if err != nil {
			return nil, fmt.Errorf("whragent: building the knowledge catalog: %w", err)
		}
	}

	notes := workspace.New(workspace.Limits{})
	for path, content := range cfg.Files {
		if err := notes.Seed(path, content); err != nil {
			return nil, fmt.Errorf("whragent: seeding %s: %w", path, err)
		}
	}

	toolTimeout := cfg.ToolTimeout
	if toolTimeout <= 0 {
		toolTimeout = 2 * time.Minute
	}
	var compact *harness.CompactPolicy
	if cfg.ContextTokens > 0 {
		compact = &harness.CompactPolicy{ContextTokens: cfg.ContextTokens}
	}

	// The code-mode guide only goes in the prompt when the tools exist; a
	// convention for tools the model cannot see is wasted prefix.
	var extra string
	if cfg.CodeMode {
		extra = codemode.PromptGuide
	}

	budget := cfg.Budget
	if budget.MaxIterations <= 0 {
		budget.MaxIterations = 24
	}
	if budget.TurnTimeout <= 0 {
		budget.TurnTimeout = 5 * time.Minute
	}
	childBudget := cfg.ChildBudget
	if childBudget.MaxIterations <= 0 {
		childBudget.MaxIterations = 8
	}
	if childBudget.MaxTokens <= 0 {
		childBudget.MaxTokens = 100_000
	}
	if childBudget.TurnTimeout <= 0 {
		childBudget.TurnTimeout = toolTimeout
	}

	agent := &Agent{
		api:      cfg.API,
		provider: cfg.Provider,
		grant:    grant,
		prompt: harness.BuildPrompt(harness.Brief{
			FunctionGuide: guidance.FunctionGuide,
			Grant:         grant,
			Playbooks:     guides.Refs(),
			Workspace:     true,
			Identity:      identity,
			Extra:         extra,
		}),
		notes:       notes,
		guides:      guides,
		knowledge:   knowledge,
		identity:    identity,
		exaAPIKey:   cfg.ExaAPIKey,
		destructive: cfg.Destructive,
		connections: cfg.Connections,
		codeMode:    cfg.CodeMode,
		toolTimeout: toolTimeout,
		childBudget: childBudget,
		logger:      logger,
		budget:      budget,
		compact:     compact,
		store:       cfg.Store,
	}

	kit, err := agent.assembleKit(notes)
	if err != nil {
		return nil, err
	}
	agent.kit = kit
	return agent, nil
}

// assembleKit builds a complete guarded kit bound to one workspace and optional
// per-session guards (such as sessionstore analytics). Because code mode binds
// the final guarded kit, in-program calls see the exact same guard chain.
func (a *Agent) assembleKit(notes *workspace.Workspace, extraGuards ...harness.Guard) (*harness.Kit, error) {
	groups := [][]harness.Tool{
		relay.Tools(a.api, relay.Options{
			Destructive: a.destructive, Connections: a.connections,
		}),
		docs.Tools(docs.Options{}),
		a.knowledge.Tools(),
		webtools.Tools(webtools.Options{ExaAPIKey: a.exaAPIKey}),
		workspace.Tools(notes),
		a.guides.Tools(),
	}
	var code *codemode.Group
	if a.codeMode {
		code = codemode.New(codemode.Options{})
		groups = append(groups, code.Tools())
	}
	baseKit, err := harness.NewKit(groups...)
	if err != nil {
		return nil, fmt.Errorf("whragent: assembling the base kit: %w", err)
	}

	spill := workspace.NewOutputSpill(notes)
	baseGuards := []harness.Guard{
		harness.LimitDuration(a.toolTimeout),
		// An oversized result is spilled to the workspace rather than truncated,
		// so the agent can still page through what it fetched.
		harness.LimitOutput(48<<10, spill.Save),
		harness.Record(func(_ context.Context, t harness.Trace) {
			a.logger.Info("tool call",
				"tool", t.Tool, "needs", t.Needs.String(), "grant", t.Grant,
				"refused", t.Refused, "failed", t.Failed,
				"ms", t.Duration.Milliseconds(), "result", t.Summary)
		}),
	}
	baseKit = baseKit.Guarded(baseGuards...)

	// Research sub-agents run against the base kit — the one without the
	// delegation tool or parent sessionstore guard — so a child cannot delegate
	// again and its tool calls do not inflate the parent session's analytics.
	children, err := subagents.New(subagents.Config{
		Provider: a.provider,
		Kit:      baseKit,
		Ceiling:  subagents.DefaultResearchGrant,
		Prompt: func(childGrant harness.Grant) string {
			return harness.BuildPrompt(harness.Brief{
				FunctionGuide: guidance.FunctionGuide,
				Grant:         childGrant,
				Playbooks:     a.guides.Refs(),
				Identity:      a.identity,
				Extra:         subagents.ChildPrompt,
			})
		},
		Budget:  a.childBudget,
		Logger:  a.logger,
		Compact: a.compact,
	})
	if err != nil {
		return nil, fmt.Errorf("whragent: assembling sub-agents: %w", err)
	}

	kit, err := harness.NewKit(baseKit.Tools(), children.Tools())
	if err != nil {
		return nil, fmt.Errorf("whragent: assembling the parent kit: %w", err)
	}
	parentGuards := append(append([]harness.Guard{}, baseGuards...), extraGuards...)
	kit = kit.Guarded(parentGuards...)

	if code != nil {
		// Bind the finished, guarded kit (including any session-scoped store
		// guard) so in-program calls pass the exact same chain.
		code.Bind(kit)
	}
	return kit, nil
}

// cloneWorkspace copies any seeded or pre-populated entries from the agent's
// template workspace into a fresh session-scoped workspace so concurrent or
// sequential conversations never leak scratch files or spilled outputs.
func cloneWorkspace(src *workspace.Workspace) (*workspace.Workspace, error) {
	dst := workspace.New(src.Limits())
	for _, meta := range src.List() {
		entry, err := src.Read(meta.Path)
		if err != nil {
			return nil, err
		}
		var writeErr error
		switch entry.Origin {
		case workspace.FromHost:
			writeErr = dst.Seed(entry.Path, entry.Content)
		case workspace.FromTool:
			writeErr = dst.StoreToolOutput(entry.Path, entry.Content)
		default:
			writeErr = dst.Write(entry.Path, entry.Content)
		}
		if writeErr != nil {
			return nil, writeErr
		}
	}
	return dst, nil
}

// Model names the provider and model answering, for a header or a log line.
func (a *Agent) Model() string { return a.provider.Name() }

// Kit is what the agent can reach. A host renders this to show capabilities.
func (a *Agent) Kit() *harness.Kit { return a.kit }

// Grant is what this agent may do.
func (a *Agent) Grant() harness.Grant { return a.grant }

// Prompt is the assembled system prompt.
func (a *Agent) Prompt() string { return a.prompt }

// Playbooks are the runtime guides in the prompt.
func (a *Agent) Playbooks() *playbooks.Set { return a.guides }

// Workspace is the agent's seed template workspace. A host seeds files here
// before calling Start; each Conversation receives an isolated clone on
// Conversation.Workspace where runtime writes and spilled outputs land.
func (a *Agent) Workspace() *workspace.Workspace { return a.notes }

// Knowledge is the documentation catalog, shareable across agents.
func (a *Agent) Knowledge() *knowledgetools.Catalog { return a.knowledge }

// Budget bounds one turn.
func (a *Agent) Budget() harness.Budget { return a.budget }

// Conversation is a running session plus what the host needs to talk about it:
// which conversation it is, and whether it picked up an existing one.
type Conversation struct {
	*harness.Session
	// ID names the conversation. Pass it back to Start to resume.
	ID string
	// Resumed is true when history was loaded from the store.
	Resumed bool
	// Restored counts the messages loaded. Zero on a fresh conversation.
	Restored int
	// Workspace is this conversation's isolated in-memory workspace.
	Workspace *workspace.Workspace
}

// Start opens a conversation. With an empty id a new one is created; with an
// id and a Store the stored history is loaded and the conversation continues
// where it stopped, including any prompt that was admitted but never finished.
//
// Every persistence hook is wired here rather than left to the caller, because
// wiring some of them is worse than wiring none: a session that records turns
// but not checkpoints loses a mid-turn crash, and one that records history but
// not admissions can replay a live mutation on restart.
func (a *Agent) Start(ctx context.Context, sessionID string) (*Conversation, error) {
	if sessionID == "" {
		var err error
		if sessionID, err = NewSessionID(); err != nil {
			return nil, err
		}
	}

	notes, err := cloneWorkspace(a.notes)
	if err != nil {
		return nil, fmt.Errorf("whragent: preparing conversation workspace: %w", err)
	}
	var extraGuards []harness.Guard
	if a.store != nil {
		extraGuards = append(extraGuards, a.store.Guard(sessionID))
	}
	convKit, err := a.assembleKit(notes, extraGuards...)
	if err != nil {
		return nil, err
	}

	setup := harness.Setup{
		Provider:  a.provider,
		Kit:       convKit,
		Grant:     a.grant,
		Prompt:    a.prompt,
		Logger:    a.logger,
		Compact:   a.compact,
		SessionID: sessionID,
	}

	conv := &Conversation{ID: sessionID, Workspace: notes}
	if a.store != nil {
		history, found, err := a.store.History(ctx, sessionID)
		if err != nil {
			return nil, fmt.Errorf("whragent: loading history for %s: %w", sessionID, err)
		}
		conv.Resumed, conv.Restored = found, len(history)

		recorder := a.store.Recorder(sessionID)
		setup.History = history
		setup.Admissions = a.store.Admissions(sessionID)
		setup.OnCheckpoint = a.store.Checkpoint(sessionID)
		setup.OnInference = recorder.Inference
		setup.OnTurn = recorder.Hook()

		if err := a.store.Describe(ctx, sessionID, a.provider.Name(), a.grant.Label()); err != nil {
			return nil, fmt.Errorf("whragent: describing session %s: %w", sessionID, err)
		}
	}

	session, err := harness.NewSession(ctx, setup, a.budget)
	if err != nil {
		return nil, err
	}
	conv.Session = session
	return conv, nil
}

// NewSessionID mints an id with no structure a caller could read meaning into.
func NewSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
