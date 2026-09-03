package whragent_test

import (
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
	whragent "github.com/webhookrelay/agent-server-harness/examples/whr-agent"
	"github.com/webhookrelay/agent-server-harness/examples/whr-agent/relay"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
	"github.com/webhookrelay/agent-server-harness/playbooks"
	"github.com/webhookrelay/agent-server-harness/sessionstore"
	"github.com/webhookrelay/agent-server-harness/tools/codemode"
)

// build assembles the real agent. Nothing here calls out: a dummy key is
// enough, because every assertion is about what the agent can reach rather
// than what an API returns.
func build(t *testing.T, cfg whragent.Config) *whragent.Agent {
	t.Helper()
	if cfg.API == nil {
		api, err := webhookrelay.NewWithAPIKey("sk-test", webhookrelay.WithHTTPClient(&http.Client{}))
		require.NoError(t, err)
		cfg.API = api
	}
	if cfg.Provider == nil {
		cfg.Provider = harnesstest.Script()
	}
	if cfg.Playbooks == nil {
		set := playbooks.NewSet()
		if dir := os.Getenv("PLAYBOOKS_DIR"); dir != "" {
			if loaded, err := playbooks.Load(dir); err == nil {
				set = loaded
			}
		}
		cfg.Playbooks = set
	}
	if cfg.ExaAPIKey == "" {
		cfg.ExaAPIKey = "test"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	agent, err := whragent.New(cfg)
	require.NoError(t, err)
	return agent
}

func fullAgent(t *testing.T) *whragent.Agent {
	t.Helper()
	return build(t, whragent.Config{Destructive: true, Grant: harness.Custodian})
}

// The generic conformance suite, run against the real assembly: every tool
// well-formed, every one refused under an empty grant, unknown tools
// survivable. This is what any host should run against its own kit.
func TestKitConformance(t *testing.T) {
	suite.Run(t, &harnesstest.KitSuite{Kit: fullAgent(t).Kit()})
}

// The whole capability graph must compose, and the presets must partition it
// the way the README claims.
func TestPresetsPartitionTheFullKit(t *testing.T) {
	agent := fullAgent(t)
	kit := agent.Kit()

	advisor := len(kit.Available(harness.Advisor))
	assistant := len(kit.Available(harness.Assistant))
	custodian := len(kit.Available(harness.Custodian))
	total := len(kit.Tools())

	require.Empty(t, kit.Available(harness.Locked), "the locked grant permitted a tool")
	require.Less(t, advisor, assistant, "presets should nest strictly")
	require.Less(t, assistant, custodian, "presets should nest strictly")
	require.Equal(t, total, custodian, "custodian should reach every tool")

	t.Logf("%d tools — advisor %d, assistant %d, custodian %d (playbooks: %d)",
		total, advisor, assistant, custodian, agent.Playbooks().Len())
}

// Nothing an advisor session can call may change customer state. This is the
// claim the grant model exists to make, checked against the real tool list
// rather than a hand-maintained allowlist.
func TestAdvisorSeesNothingThatMutates(t *testing.T) {
	for _, tool := range fullAgent(t).Kit().Available(harness.Advisor) {
		// The agent's own scratch space is not customer state, so notes are
		// excluded — everything else must be read-only.
		if tool.Needs.Domain == harness.DomainNotes {
			continue
		}
		require.Zero(t, tool.Needs.Access&(harness.Change|harness.Drop),
			"advisor can call %s, which needs %s", tool.Name, tool.Needs)
	}
}

// Deleting tools must be absent unless the host opted in, independently of the
// grant. Two locks, not one.
func TestDestructiveToolsAreAbsentUnlessRequested(t *testing.T) {
	kit := build(t, whragent.Config{Grant: harness.Custodian}).Kit()
	for _, tool := range kit.Tools() {
		// The agent's own scratch space is not customer state, and clearing a
		// note it wrote itself is not the deletion this lock exists for.
		if tool.Needs.Domain == harness.DomainNotes {
			continue
		}
		require.Zero(t, tool.Needs.Access&harness.Drop,
			"%s was registered without Config.Destructive", tool.Name)
	}
	// Even a custodian cannot delete when the tools do not exist.
	out := kit.Run(t.Context(), harness.Call{Tool: "relay_delete_bucket", Grant: harness.Custodian})
	require.True(t, out.Failed, "a deleting tool ran despite not being registered")
}

// Every tool must describe itself well enough for a model to choose it.
func TestEveryToolIsDescribed(t *testing.T) {
	for _, tool := range fullAgent(t).Kit().Tools() {
		require.GreaterOrEqual(t, len(tool.Purpose), 40,
			"%s has a thin purpose; the model chooses on this", tool.Name)
		for _, f := range tool.Params.Fields() {
			require.NotEmpty(t, f.Description(), "%s parameter %q has no description", tool.Name, f.Name())
		}
	}
}

// The debugging tools the agent needs to explain a failed delivery, and the
// permission each one costs. Naming them here means a rename or a scope change
// has to be deliberate.
func TestDebuggingToolsAreRegisteredWithTheScopesTheyClaim(t *testing.T) {
	byName := map[string]harness.Scope{}
	for _, tool := range fullAgent(t).Kit().Tools() {
		byName[tool.Name] = tool.Needs
	}
	for name, needs := range map[string]harness.Scope{
		"relay_delivery_log":           harness.Need(harness.DomainLogs, harness.See),
		"relay_delivery":               harness.Need(harness.DomainLogs, harness.See),
		"relay_function_config":        harness.Need(harness.DomainFunctions, harness.See),
		"relay_set_function_config":    harness.Need(harness.DomainFunctions, harness.Change),
		"relay_delete_function_config": harness.Need(harness.DomainFunctions, harness.Drop),
		"relay_test_function":          harness.Need(harness.DomainFunctions, harness.Run),
	} {
		require.Equal(t, needs, byName[name], "%s", name)
	}
}

// A configuration variable holds a credential, so its value must not come back
// out — not in the listing, and not in the summary a host logs and stores.
func TestFunctionConfigNeverReturnsAValue(t *testing.T) {
	for _, tool := range fullAgent(t).Kit().Tools() {
		if tool.Name != "relay_set_function_config" && tool.Name != "relay_function_config" {
			continue
		}
		require.NotContains(t, tool.Purpose, "returns the value")
	}
	// The projection is the enforcement: it has no value field at all, so
	// there is no path by which one reaches the model.
	api, err := webhookrelay.NewWithAPIKey("sk-test", webhookrelay.WithHTTPClient(&http.Client{}))
	require.NoError(t, err)
	kit, err := harness.NewKit(relay.Tools(api, relay.Options{Destructive: true}))
	require.NoError(t, err)
	for _, tool := range kit.Tools() {
		if tool.Name == "relay_function_config" {
			require.NotContains(t, string(tool.Params.JSONSchema()), "value")
		}
	}
}

// A conversation must survive the process that started it. This is the whole
// point of -db: the second agent shares nothing with the first except the file.
func TestConversationsResumeFromSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.db")

	first := build(t, whragent.Config{
		Provider: harnesstest.Script(harnesstest.Text("Two buckets, both healthy.")),
		Store:    openStore(t, path),
	})
	conv, err := first.Start(t.Context(), "")
	require.NoError(t, err)
	require.False(t, conv.Resumed)
	require.NoError(t, conv.Send("how are my buckets?"))
	drain(t, conv)
	id := conv.ID
	conv.Close()

	// A different agent, a different store handle, the same file.
	second := build(t, whragent.Config{
		Provider: harnesstest.Script(harnesstest.Text("Still two, still healthy.")),
		Store:    openStore(t, path),
	})
	resumed, err := second.Start(t.Context(), id)
	require.NoError(t, err)
	defer resumed.Close()
	require.True(t, resumed.Resumed, "the stored conversation was not found")
	require.NotZero(t, resumed.Restored, "history came back empty")
	require.Equal(t, id, resumed.ID)

	require.NoError(t, resumed.Send("and now?"))
	drain(t, resumed)

	// Both turns are on the record, in order: resuming has to mean the second
	// turn joined the first conversation, not that an id was reused.
	store := openStore(t, path)
	prompts, err := store.Prompts(t.Context(), id, 0)
	require.NoError(t, err)
	require.Len(t, prompts, 2)
	require.Equal(t, "how are my buckets?", prompts[0].Text)
	require.Equal(t, "and now?", prompts[1].Text)
}

// An id that was never stored is a new conversation, not an error: a host
// passing its own request id should not have to check first.
func TestAnUnknownConversationIdStartsFresh(t *testing.T) {
	agent := build(t, whragent.Config{Store: openStore(t, filepath.Join(t.TempDir(), "relay.db"))})
	conv, err := agent.Start(t.Context(), "never-seen")
	require.NoError(t, err)
	defer conv.Close()
	require.False(t, conv.Resumed)
	require.Zero(t, conv.Restored)
	require.Equal(t, "never-seen", conv.ID)
}

func openStore(t *testing.T, path string) *sessionstore.Store {
	t.Helper()
	store, err := whragent.OpenSQLite(path)
	require.NoError(t, err)
	return store
}

func drain(t *testing.T, conv *whragent.Conversation) {
	t.Helper()
	for event := range conv.Events() {
		if event.Type == harness.EventDone {
			return
		}
	}
	t.Fatal("the turn ended without EventDone")
}

// Code mode is opt-in, and opting in has to grant the code domain: the presets
// predate that domain, so a kit carrying code_execute under an unwidened grant
// would register the tool and never show it to the model (invariant 4).
func TestCodeModeIsAbsentUnlessRequested(t *testing.T) {
	plain := build(t, whragent.Config{})
	require.NotContains(t, toolNames(plain.Kit().Tools()), "code_execute")
	require.False(t, plain.Grant().Permits(harness.Need(codemode.Domain, harness.Run)))

	coded := build(t, whragent.Config{CodeMode: true})
	names := toolNames(coded.Kit().Available(coded.Grant()))
	require.Contains(t, names, "code_execute")
	require.Contains(t, names, "code_docs")
}

// Opting in must not widen what a program can reach. The calling convention
// changes; the authority does not.
func TestCodeModeDoesNotWidenAnythingElse(t *testing.T) {
	plain := build(t, whragent.Config{Grant: harness.Advisor})
	coded := build(t, whragent.Config{Grant: harness.Advisor, CodeMode: true})

	for _, scope := range []harness.Scope{
		harness.Need(harness.DomainRouting, harness.Change),
		harness.Need(harness.DomainFunctions, harness.Change),
		harness.Need(harness.DomainRouting, harness.Drop),
	} {
		require.Equal(t, plain.Grant().Permits(scope), coded.Grant().Permits(scope),
			"code mode changed %s", scope)
	}
	// And an advisor's programs still cannot mutate.
	require.False(t, coded.Grant().Permits(harness.Need(harness.DomainRouting, harness.Change)))
}

// The convention only belongs in the prompt when the tools exist: a guide for
// tools the model cannot see is wasted cache prefix on every single call.
func TestTheCodeModeGuideTracksTheTools(t *testing.T) {
	require.NotContains(t, build(t, whragent.Config{}).Prompt(), "code_execute")
	require.Contains(t, build(t, whragent.Config{CodeMode: true}).Prompt(), "code_execute")
}

func toolNames(tools []harness.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}
