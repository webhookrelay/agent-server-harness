package harness

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// countingTool records whether it actually ran — the point of a rule is that
// a matching call never does.
func countingTool(name string, needs Scope, ran *int) Tool {
	return Tool{
		Name: name, Purpose: "test tool " + name, Params: NoParams(), Needs: needs,
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			*ran++
			return Say("ran " + name), nil
		},
	}
}

func runWith(t *testing.T, k *Kit, tool, args string, grant Grant) Output {
	t.Helper()
	return k.Run(context.Background(), Call{
		Tool: tool, Args: json.RawMessage(args), Grant: grant,
	})
}

// The gap rules close: a scope says "may delete", a rule says "not that one".
func TestRestrictBlocksByArgumentNotJustTool(t *testing.T) {
	var ran int
	k := mustKit(t, countingTool("relay_delete_bucket", Need(DomainRouting, Drop), &ran)).
		Guarded(Restrict(ArgRule{
			Tool: "relay_delete_*", Field: "ref", Match: "prod*",
			Reason: "Production buckets go through the change process.",
		}))

	out := runWith(t, k, "relay_delete_bucket", `{"ref":"prod-payments"}`, Custodian)
	if !out.Failed || ran != 0 {
		t.Fatalf("a rule-matched call executed anyway: ran=%d %+v", ran, out)
	}
	if !strings.Contains(out.Body, "change process") {
		t.Fatalf("the model was not given the rule's reason: %q", out.Body)
	}

	// Same tool, different argument: the rule stays out of the way.
	out = runWith(t, k, "relay_delete_bucket", `{"ref":"staging-hooks"}`, Custodian)
	if out.Failed || ran != 1 {
		t.Fatalf("a non-matching call was blocked: ran=%d %+v", ran, out)
	}

	// Values are matched case-insensitively; models re-case identifiers.
	if out := runWith(t, k, "relay_delete_bucket", `{"ref":"PROD-payments"}`, Custodian); !out.Failed {
		t.Fatal("a re-cased value slipped past the rule")
	}
}

// An empty Field tests the raw JSON, catching values wherever they nest.
func TestRestrictRawArgsCatchNestedValues(t *testing.T) {
	var ran int
	k := mustKit(t, countingTool("relay_create_output", Need(DomainRouting, Change), &ran)).
		Guarded(Restrict(ArgRule{
			Tool: "*", Match: "*.internal.corp*",
			Reason: "Internal endpoints are configured by the platform team.",
		}))

	out := runWith(t, k, "relay_create_output",
		`{"bucket":"a","destination":"https://api.internal.corp/hook"}`, Assistant)
	if !out.Failed || ran != 0 {
		t.Fatalf("a nested value slipped past a raw-args rule: ran=%d", ran)
	}
}

// Rules narrow, never widen: a call outside the grant is still refused even
// when no rule matches it.
func TestRestrictCannotWidenTheGrant(t *testing.T) {
	var ran int
	k := mustKit(t, countingTool("relay_delete_bucket", Need(DomainRouting, Drop), &ran)).
		Guarded(Restrict(ArgRule{Tool: "other_*", Match: "*", Reason: "irrelevant"}))

	out := runWith(t, k, "relay_delete_bucket", `{"ref":"staging"}`, Assistant)
	if !out.Refused || ran != 0 {
		t.Fatalf("the rules guard weakened the grant check: ran=%d %+v", ran, out)
	}
}

// An incomplete rule fails closed for the rule — it never fires — rather
// than blocking every call.
func TestRestrictIncompleteRuleNeverFires(t *testing.T) {
	var ran int
	k := mustKit(t, countingTool("reader2", Need(DomainRouting, See), &ran)).
		Guarded(Restrict(ArgRule{Tool: "*", Reason: "no match pattern"}))

	if out := runWith(t, k, "reader2", `{"q":"anything"}`, Advisor); out.Failed || ran != 1 {
		t.Fatalf("a rule with no Match blocked calls: ran=%d %+v", ran, out)
	}
}
