package codemode_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
	"github.com/webhookrelay/agent-server-harness/tools/codemode"
)

var (
	editor = harness.NewGrant("editor",
		harness.Need(codemode.Domain, harness.See|harness.Run),
		harness.Need(harness.DomainRouting, harness.See|harness.Change))
	viewer = harness.NewGrant("viewer",
		harness.Need(codemode.Domain, harness.See|harness.Run),
		harness.Need(harness.DomainRouting, harness.See))
)

// rig builds a kit holding two ordinary tools plus the code-mode group, bound
// the way a host does it: assemble, guard, bind.
func rig(t *testing.T, opts codemode.Options, guards ...harness.Guard) (*harness.Kit, *atomic.Int32) {
	t.Helper()
	var created atomic.Int32
	itemCreate := harness.Tool{
		Name:    "item_create",
		Purpose: "Create one item. Use it to add things.",
		Params:  harness.Object(harness.Text("name", "The item name.").Required()),
		Needs:   harness.Need(harness.DomainRouting, harness.Change),
		Invoke: func(_ context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Name string `json:"name"`
			}](args)
			if err != nil || a.Name == "" {
				return harness.Problem("name is required"), nil
			}
			created.Add(1)
			return harness.Data(map[string]any{"id": fmt.Sprintf("itm-%d", created.Load()), "name": a.Name}), nil
		},
	}
	itemList := harness.Tool{
		Name:    "item_list",
		Purpose: "List items. Use it to see what exists.",
		Params:  harness.NoParams(),
		Needs:   harness.Need(harness.DomainRouting, harness.See),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			return harness.Data([]map[string]any{{"id": "itm-0", "name": "seed"}}), nil
		},
	}

	code := codemode.New(opts)
	kit, err := harness.NewKit([]harness.Tool{itemCreate, itemList}, code.Tools())
	require.NoError(t, err)
	kit = kit.Guarded(guards...)
	code.Bind(kit)
	return kit, &created
}

func execute(t *testing.T, kit *harness.Kit, grant harness.Grant, program string) harness.Output {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"code": program})
	require.NoError(t, err)
	return kit.Run(context.Background(), harness.Call{Tool: "code_execute", Args: raw, Grant: grant})
}

// The reason the package exists: many calls, one step, results the program
// can traverse as data.
func TestOneProgramManyCalls(t *testing.T) {
	kit, created := rig(t, codemode.Options{})
	out := execute(t, kit, editor, `
		var existing = tools.item_list();
		var made = [];
		for (var i = 0; i < 3; i++) {
			var item = tools.item_create({name: "bulk-" + i});
			made.push(item.id);
		}
		console.log("had", existing.length, "existing");
		return {created: made, hadBefore: existing.length};
	`)
	require.False(t, out.Failed, out.Body)
	require.EqualValues(t, 3, created.Load(), "the program's calls did not execute")
	require.Contains(t, out.Body, "itm-3")
	require.Contains(t, out.Body, "had 1 existing", "console output was lost")
}

func TestProgramCanTraverseStructuredResultWithGuidance(t *testing.T) {
	withGuidance := harness.Tool{
		Name: "create_with_guidance", Purpose: "Create and return an ID.", Params: harness.NoParams(),
		Needs: harness.Need(harness.DomainRouting, harness.Change),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			return harness.Data(map[string]string{"id": "made-1"}).
				Plus("Now test it before attaching it."), nil
		},
	}
	code := codemode.New(codemode.Options{})
	kit, err := harness.NewKit([]harness.Tool{withGuidance}, code.Tools())
	require.NoError(t, err)
	code.Bind(kit)

	out := execute(t, kit, editor, `return tools.create_with_guidance().id;`)
	require.False(t, out.Failed, out.Body)
	require.Contains(t, out.Body, "made-1",
		"code mode discarded the structured ID and forced a later lookup")
}

func TestCodeModeGuidanceReusesKnownSchemasAndKeepsResultsSmall(t *testing.T) {
	require.Contains(t, codemode.PromptGuide, "identical to the top-level")
	require.Contains(t, codemode.PromptGuide, "do not look up the same signature twice")
	require.Contains(t, codemode.PromptGuide, "required realistic test")
	require.Contains(t, codemode.PromptGuide, "never spend a call on a throwaway syntax probe")
	require.Contains(t, codemode.PromptGuide, "not callable as tools.code_docs")

	code := codemode.New(codemode.Options{})
	tools := code.Tools()
	require.Len(t, tools, 2)
	require.Contains(t, tools[0].Purpose, "avoid optional test matrices")
	require.Contains(t, tools[1].Purpose, "do not call this preemptively")
	require.Contains(t, string(tools[0].Params.JSONSchema()), "Never use await")
}

// Invariant 4, inside programs: what the grant does not permit is not bound.
func TestUnpermittedToolsAreNotBound(t *testing.T) {
	kit, created := rig(t, codemode.Options{})

	out := execute(t, kit, viewer, `return tools.item_create({name: "sneaky"});`)
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "has no member 'item_create'",
		"the unpermitted tool existed in the catalog: %s", out.Body)
	require.Zero(t, created.Load())

	// code_docs keeps the same story.
	raw, _ := json.Marshal(map[string]string{})
	docs := kit.Run(context.Background(), harness.Call{Tool: "code_docs", Args: raw, Grant: viewer})
	require.NotContains(t, docs.Body, "item_create", "docs advertised an uncallable tool")
	require.Contains(t, docs.Body, "item_list")
	require.NotContains(t, docs.Body, "code_execute", "the program catalog offered code mode to itself")
}

// Ask-mode: Askable makes a tool visible; the call itself still needs the
// approval guard to widen it — per-call authorization survives inside a
// program.
func TestAskableToolsNeedTheApprovalGuard(t *testing.T) {
	askable := harness.NewGrant("askable", harness.Need(harness.DomainRouting, harness.Change))

	// Visible but never approved: the call throws, and the program can see why.
	kit, created := rig(t, codemode.Options{Askable: askable})
	out := execute(t, kit, viewer, `
		try {
			tools.item_create({name: "x"});
			return "created";
		} catch (e) {
			return "blocked: " + e.message;
		}
	`)
	require.False(t, out.Failed, out.Body)
	require.Contains(t, out.Body, "blocked:")
	require.Zero(t, created.Load(), "an unapproved call executed")

	// Same setup with an approving guard: the call proceeds.
	approved := 0
	kit, created = rig(t, codemode.Options{Askable: askable},
		harness.AskFirst(func(_ context.Context, tool string, _ harness.Scope) (bool, string) {
			approved++
			return true, ""
		}))
	out = execute(t, kit, viewer, `return tools.item_create({name: "x"}).id;`)
	require.False(t, out.Failed, out.Body)
	require.EqualValues(t, 1, created.Load())
	require.Equal(t, 1, approved, "the approval guard never saw the in-program call")
}

// Every in-program call goes through the guard chain: recorded, and subject
// to argument rules.
func TestGuardsSeeInProgramCalls(t *testing.T) {
	var traced []string
	kit, created := rig(t, codemode.Options{},
		harness.Record(func(_ context.Context, tr harness.Trace) {
			traced = append(traced, tr.Tool)
		}),
		harness.Restrict(harness.ArgRule{
			Tool: "item_create", Field: "name", Match: "prod*",
			Reason: "Production items are made through the change process.",
		}))

	out := execute(t, kit, editor, `
		var results = [];
		try { results.push(tools.item_create({name: "prod-db"}).id); }
		catch (e) { results.push("denied"); }
		results.push(tools.item_create({name: "staging-db"}).id);
		return results;
	`)
	require.False(t, out.Failed, out.Body)
	require.Contains(t, out.Body, "denied", "the Restrict rule did not reach the in-program call")
	require.EqualValues(t, 1, created.Load())
	// Outer code_execute + two inner calls, all on the record.
	require.Equal(t, []string{"item_create", "item_create", "code_execute"}, traced)
}

func TestToolCallBudgetIsEnforced(t *testing.T) {
	kit, created := rig(t, codemode.Options{MaxToolCalls: 2})
	out := execute(t, kit, editor, `
		for (var i = 0; i < 5; i++) { tools.item_create({name: "n" + i}); }
		return "done";
	`)
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "budget of 2 tool calls")
	require.EqualValues(t, 2, created.Load(), "calls kept executing past the budget")
}

func TestRunawayProgramIsInterrupted(t *testing.T) {
	kit, _ := rig(t, codemode.Options{PerCallTimeout: 50 * time.Millisecond})
	start := time.Now()
	out := execute(t, kit, editor, `while (true) {}`)
	require.True(t, out.Failed)
	require.Less(t, time.Since(start), 5*time.Second, "the interrupt did not fire")
	require.Contains(t, out.Body, "time limit")
}

func TestProgramErrorsComeBackFixable(t *testing.T) {
	kit, _ := rig(t, codemode.Options{})
	out := execute(t, kit, editor, `
		console.log("about to break");
		nosuchthing.at.all;
	`)
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "Fix the program")
	require.Contains(t, out.Body, "about to break", "logs before the failure were lost")
}

func TestDocsRenderAFullSignature(t *testing.T) {
	kit, _ := rig(t, codemode.Options{})
	raw, _ := json.Marshal(map[string]string{"tool": "item_create"})
	out := kit.Run(context.Background(), harness.Call{Tool: "code_docs", Args: raw, Grant: editor})
	require.False(t, out.Failed, out.Body)
	require.Contains(t, out.Body, "tools.item_create")
	require.Contains(t, out.Body, "name (string, required)")
}

// Fail closed on misuse: without the grant on the context (a host calling
// Invoke directly, bypassing the kit) nothing may dispatch.
func TestExecuteFailsClosedWithoutACallGrant(t *testing.T) {
	code := codemode.New(codemode.Options{})
	kit, err := harness.NewKit(code.Tools())
	require.NoError(t, err)
	code.Bind(kit)

	tool, ok := kit.Find("code_execute")
	require.True(t, ok)
	raw, _ := json.Marshal(map[string]string{"code": "return 1;"})
	out, err := tool.Invoke(context.Background(), raw)
	require.NoError(t, err)
	require.True(t, out.Failed, "a grantless invocation was allowed to run a program")
}

func TestUnboundGroupSaysSo(t *testing.T) {
	code := codemode.New(codemode.Options{})
	kit, err := harness.NewKit(code.Tools())
	require.NoError(t, err)
	// Bind deliberately not called.
	raw, _ := json.Marshal(map[string]string{"code": "return 1;"})
	out := kit.Run(context.Background(), harness.Call{Tool: "code_execute", Args: raw,
		Grant: harness.NewGrant("g", harness.Need(codemode.Domain, harness.Run))})
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "not wired")
}

// The generic conformance suite holds for this group like any other.
func TestCodemodeKitConformance(t *testing.T) {
	kit, _ := rig(t, codemode.Options{})
	suite.Run(t, &harnesstest.KitSuite{Kit: kit})
}

// The most common program mistake gets the fastest possible correction: name
// it before goja produces a cryptic error for it.
func TestAwaitIsCaughtBeforeExecution(t *testing.T) {
	kit, created := rig(t, codemode.Options{})
	out := execute(t, kit, editor, `var b = await tools.item_create({name: "x"}); return b;`)
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "synchronous", "the await trap was not named: %s", out.Body)
	require.Zero(t, created.Load())

	// The word inside a string is not the keyword; the program must run.
	out = execute(t, kit, editor, `return "we await the results";`)
	require.False(t, out.Failed, out.Body)
}

// Models reach for "name" or "tools" as the parameter; honoring the alias
// beats a wasted round trip.
func TestDocsAcceptParameterAliases(t *testing.T) {
	kit, _ := rig(t, codemode.Options{})
	for _, key := range []string{"tool", "name", "tools"} {
		raw, _ := json.Marshal(map[string]string{key: "item_create"})
		out := kit.Run(context.Background(), harness.Call{Tool: "code_docs", Args: raw, Grant: editor})
		require.Contains(t, out.Body, "name (string, required)",
			"alias %q did not resolve to the signature: %s", key, out.Body)
	}
}

// A program that wraps its calls in try/catch used to swallow the budget error
// and keep looping: every further call refused, each failure indistinguishable
// from an ordinary per-call error, and the program finishing on partial data it
// had no reason to distrust. A budget a program can decide to ignore is not a
// budget, so exhaustion now interrupts the VM instead of throwing.
func TestABudgetExhaustionCannotBeCaught(t *testing.T) {
	var dispatched atomic.Int32
	counter := harness.Tool{
		Name: "count", Purpose: "Count one call, for testing the in-program budget.",
		Params: harness.NoParams(), Needs: harness.Need(harness.DomainNotes, harness.See),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			dispatched.Add(1)
			return harness.Say("ok"), nil
		},
	}
	group := codemode.New(codemode.Options{MaxToolCalls: 5})
	kit, err := harness.NewKit([]harness.Tool{counter}, group.Tools())
	require.NoError(t, err)
	group.Bind(kit)

	grant := harness.NewGrant("test",
		harness.Need(harness.DomainNotes, harness.See),
		harness.Need(codemode.Domain, harness.See|harness.Run))

	out := kit.Run(t.Context(), harness.Call{
		Tool: "code_execute", Grant: grant,
		Args: json.RawMessage(`{"code":"let ok=0, caught=0;\nfor (let i=0;i<40;i++){ try { tools.count(); ok++ } catch (e) { caught++ } }\nreturn {ok, caught}"}`),
	})

	require.True(t, out.Failed, "the program finished despite blowing its budget")
	require.Contains(t, out.Body, "budget of 5 tool calls")
	require.Equal(t, int32(5), dispatched.Load(),
		"more calls reached the kit than the budget allows")
}

// The reported count must be calls that actually ran. It counted attempts, so
// a program that tried 134 times against a cap of 50 reported 134 — a number
// no host could reconcile with its own tool-call records.
func TestTheReportedCountIsCallsThatRan(t *testing.T) {
	var dispatched atomic.Int32
	counter := harness.Tool{
		Name: "count", Purpose: "Count one call, for testing the in-program budget.",
		Params: harness.NoParams(), Needs: harness.Need(harness.DomainNotes, harness.See),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			dispatched.Add(1)
			return harness.Say("ok"), nil
		},
	}
	group := codemode.New(codemode.Options{MaxToolCalls: 10})
	kit, err := harness.NewKit([]harness.Tool{counter}, group.Tools())
	require.NoError(t, err)
	group.Bind(kit)

	out := kit.Run(t.Context(), harness.Call{
		Tool: "code_execute",
		Grant: harness.NewGrant("test",
			harness.Need(harness.DomainNotes, harness.See),
			harness.Need(codemode.Domain, harness.See|harness.Run)),
		Args: json.RawMessage(`{"code":"for (let i=0;i<3;i++) tools.count(); return 'done'"}`),
	})
	require.False(t, out.Failed)
	require.Equal(t, int32(3), dispatched.Load())
	require.Contains(t, out.Label, "3 tool calls")
}
