package harness_test

import (
	"net/http"
	"os"
	"testing"

	"github.com/glebarez/sqlite"
	webhookrelay "github.com/webhookrelay/webhookrelay-go"
	"gorm.io/gorm"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
	"github.com/webhookrelay/agent-server-harness/memory"
	"github.com/webhookrelay/agent-server-harness/playbooks"
	"github.com/webhookrelay/agent-server-harness/subagents"
	docstools "github.com/webhookrelay/agent-server-harness/tools/docs"
	knowledgetools "github.com/webhookrelay/agent-server-harness/tools/knowledge"
	relaytools "github.com/webhookrelay/agent-server-harness/tools/relay"
	webtools "github.com/webhookrelay/agent-server-harness/tools/web"
	"github.com/webhookrelay/agent-server-harness/workspace"
)

func fullKit(t *testing.T) (*harness.Kit, *playbooks.Set) {
	t.Helper()
	api, err := webhookrelay.NewWithAPIKey("sk-test", webhookrelay.WithHTTPClient(&http.Client{}))
	if err != nil {
		t.Fatal(err)
	}

	set := playbooks.NewSet()
	if dir := os.Getenv("PLAYBOOKS_DIR"); dir != "" {
		if loaded, err := playbooks.Load(dir); err == nil {
			set = loaded
		}
	}
	knowledge, err := knowledgetools.New(knowledgetools.Options{Sources: []knowledgetools.Source{{
		Name: "webhookrelay", IndexURL: "https://webhookrelay.com/llms.txt",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	memories, err := memory.New(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	memoryTools, err := memories.Tools("test-tenant", memory.Options{Destructive: true})
	if err != nil {
		t.Fatal(err)
	}

	baseKit, err := harness.NewKit(
		relaytools.Tools(api, relaytools.Options{Destructive: true}),
		docstools.Tools(docstools.Options{}),
		knowledge.Tools(),
		memoryTools,
		webtools.Tools(webtools.Options{ExaAPIKey: "test"}),
		workspace.Tools(workspace.New(workspace.Limits{})),
		set.Tools(),
	)
	if err != nil {
		t.Fatalf("assembling the full kit: %v", err)
	}
	children, err := subagents.New(subagents.Config{
		Provider: harnesstest.Script(),
		Kit:      baseKit,
		Ceiling:  subagents.DefaultResearchGrant,
		Prompt: func(grant harness.Grant) string {
			return harness.BuildPrompt(harness.Brief{Grant: grant, Extra: subagents.ChildPrompt})
		},
	})
	if err != nil {
		t.Fatalf("assembling sub-agents: %v", err)
	}
	kit, err := harness.NewKit(baseKit.Tools(), children.Tools())
	if err != nil {
		t.Fatalf("assembling the parent kit: %v", err)
	}
	return kit, set
}

// The whole capability graph must compose, and the presets must partition it
// the way the README claims. Nothing here calls out; a dummy key is enough.
func TestPresetsPartitionTheFullKit(t *testing.T) {
	kit, set := fullKit(t)

	advisor := len(kit.Available(harness.Advisor))
	assistant := len(kit.Available(harness.Assistant))
	custodian := len(kit.Available(harness.Custodian))
	total := len(kit.Tools())

	if len(kit.Available(harness.Locked)) != 0 {
		t.Error("the locked grant permitted a tool")
	}
	if !(advisor < assistant && assistant < custodian) {
		t.Fatalf("presets should nest strictly: advisor=%d assistant=%d custodian=%d",
			advisor, assistant, custodian)
	}
	if custodian != total {
		t.Errorf("custodian should reach every tool: %d of %d", custodian, total)
	}

	t.Logf("%d tools — advisor %d, assistant %d, custodian %d (playbooks: %d)",
		total, advisor, assistant, custodian, set.Len())
}

// Nothing an advisor session can call may change customer state. This is the
// claim the grant model exists to make, checked against the real tool list
// rather than against a hand-maintained allowlist.
func TestAdvisorSeesNothingThatMutates(t *testing.T) {
	kit, _ := fullKit(t)

	for _, tool := range kit.Available(harness.Advisor) {
		// The agent's own scratch space is not customer state, so notes are
		// excluded — everything else must be read-only.
		if tool.Needs.Domain == harness.DomainNotes {
			continue
		}
		if tool.Needs.Access&(harness.Change|harness.Drop) != 0 {
			t.Errorf("advisor can call %s, which needs %s", tool.Name, tool.Needs)
		}
	}
}

// Deleting tools must be absent unless the host opted in, independently of the
// grant. Two locks, not one.
func TestDestructiveToolsAreAbsentUnlessRequested(t *testing.T) {
	api, err := webhookrelay.NewWithAPIKey("sk-test", webhookrelay.WithHTTPClient(&http.Client{}))
	if err != nil {
		t.Fatal(err)
	}
	kit, err := harness.NewKit(relaytools.Tools(api, relaytools.Options{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range kit.Tools() {
		if tool.Needs.Access&harness.Drop != 0 {
			t.Errorf("%s was registered without Options.Destructive", tool.Name)
		}
	}
	// Even a custodian cannot delete when the tools do not exist.
	if out := kit.Run(t.Context(), harness.Call{
		Tool: "relay_delete_bucket", Grant: harness.Custodian,
	}); !out.Failed {
		t.Error("a deleting tool ran despite not being registered")
	}
}

// Every tool must describe itself well enough for a model to choose it.
func TestEveryToolIsDescribed(t *testing.T) {
	kit, _ := fullKit(t)
	for _, tool := range kit.Tools() {
		if len(tool.Purpose) < 40 {
			t.Errorf("%s has a thin purpose (%d chars); the model chooses on this",
				tool.Name, len(tool.Purpose))
		}
		for _, f := range tool.Params.Fields() {
			if f.Description() == "" {
				t.Errorf("%s parameter %q has no description", tool.Name, f.Name())
			}
		}
	}
}
