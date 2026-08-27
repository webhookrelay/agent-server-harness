// Copyable test patterns. Each one is the smallest version of something the
// real suite does.
package example

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

// ---------------------------------------------------------------- pattern 1
// Run a tool through the kit, so the scope check and panic containment are
// part of what you exercise.

func call(t *testing.T, tools []harness.Tool, name string, args any, grant harness.Grant) harness.Output {
	t.Helper()
	kit, err := harness.NewKit(tools)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return kit.Run(context.Background(), harness.Call{Tool: name, Args: raw, Grant: grant})
}

// ---------------------------------------------------------------- pattern 2
// Assert the scope. The most valuable two lines on any new tool: it catches
// someone widening access while fixing something unrelated.

func TestToolScopeIsEnforced(t *testing.T) {
	tools := []harness.Tool{yourTool()}
	args := map[string]string{"ref": "acme"}

	if out := call(t, tools, "your_tool", args, harness.Advisor); !out.Refused {
		t.Fatal("an advisor grant was allowed to change routing")
	}
	if out := call(t, tools, "your_tool", args, harness.Assistant); out.Refused {
		t.Fatal("an assistant grant was refused a routing change")
	}
}

// ---------------------------------------------------------------- pattern 3
// A failure must tell the model what to do next, or it reads the error out to
// the user and stops.

func TestFailureIsActionable(t *testing.T) {
	out := call(t, []harness.Tool{yourTool()}, "your_tool", map[string]string{}, harness.Assistant)
	if !out.Failed {
		t.Fatal("a missing required argument was accepted")
	}
	if !strings.Contains(strings.ToLower(out.Body), "list") {
		t.Errorf("failure should point at a recovery, got: %s", out.Body)
	}
}

// ---------------------------------------------------------------- pattern 4
// Never return the SDK type. Assert it explicitly wherever the upstream struct
// carries credentials.

func TestNoCredentialsReachTheModel(t *testing.T) {
	out := call(t, []harness.Tool{toolWithSecret("s3cret")}, "your_tool",
		map[string]string{"ref": "acme"}, harness.Assistant)

	if strings.Contains(out.Body, "s3cret") {
		t.Fatal("a credential reached the model's context")
	}
}

// ---------------------------------------------------------------- pattern 5
// A blocklist test needs its allowlist counterpart. A rule that rejects
// everything satisfies every "must reject" case you can write — that is
// exactly how the ::ffff:0:0/96 bug survived until an allow case was added.

func TestValidationRejectsAndAllows(t *testing.T) {
	for _, bad := range []string{"http://localhost/", "file:///etc/passwd"} {
		if err := validate(bad); err == nil {
			t.Errorf("%s was permitted", bad)
		}
	}
	for _, good := range []string{"https://docs.stripe.com/webhooks", "https://1.1.1.1/"} {
		if err := validate(good); err != nil {
			t.Errorf("%s was blocked: %v", good, err)
		}
	}
}

// ---------------------------------------------------------------- pattern 6
// Assert on what the loop sent back to the model, not only on the events it
// emitted. This is where subtle loop bugs live.

func TestLoopReturnsResultsInOneUserMessage(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("call-1", "reader", `{}`),
		textTurn("done"),
	}}
	runTurn(t, harness.Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: harness.Advisor,
	}, harness.DefaultBudget(), "go")

	second := prov.seen[1]
	last := second.Messages[len(second.Messages)-1]
	if last.Role != llm.RoleUser || len(last.ToolResults) != 1 {
		t.Fatalf("results were not returned as a single user message: %+v", last)
	}
}

// ---------------------------------------------------------------- pattern 7
// Multi-turn: drive a turn, act on the session, drive another. This is how you
// test approval, elevation, and anything that changes between turns.

func TestApprovalUnblocksTheNextTurn(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("c1", "writer", `{}`), textTurn("blocked"),
		toolTurn("c2", "writer", `{}`), textTurn("done"),
	}}

	session, err := harness.NewSession(t.Context(), harness.Setup{
		Provider: prov, Kit: mustKit(t, reader, writer), Grant: harness.Advisor,
		Prompt: "test",
	}, harness.DefaultBudget())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	drain := func() []harness.Event {
		var events []harness.Event
		for ev := range session.Events() {
			events = append(events, ev)
			if ev.Type == harness.EventDone {
				return events
			}
		}
		return events
	}

	_ = session.Send("change something")
	if !hasType(drain(), harness.EventRefused) {
		t.Fatal("the first turn should have been refused")
	}

	if err := session.Widen(harness.Need(harness.DomainRouting, harness.Change)); err != nil {
		t.Fatal(err)
	}

	_ = session.Send("try again")
	if hasType(drain(), harness.EventRefused) {
		t.Fatal("the widened grant was not applied")
	}
}
