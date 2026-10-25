package harness

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func tool(name string, needs Scope) Tool {
	return Tool{
		Name: name, Purpose: "test tool " + name, Params: NoParams(), Needs: needs,
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			return Say("ran " + name), nil
		},
	}
}

func mustKit(t *testing.T, tools ...Tool) *Kit {
	t.Helper()
	k, err := NewKit(tools)
	if err != nil {
		t.Fatalf("NewKit: %v", err)
	}
	return k
}

var (
	reader = tool("reader", Need(DomainRouting, See))
	writer = tool("writer", Need(DomainRouting, Change))
	eraser = tool("eraser", Need(DomainRouting, Drop))
)

// The central product rule: what an agent may do is decided by the grant, not
// by which tools somebody remembered to leave out of the kit.
func TestGrantRefusesUnpermittedScope(t *testing.T) {
	k := mustKit(t, reader, writer)

	out := k.Run(context.Background(), Call{Tool: "writer", Grant: Advisor})
	if !out.Refused {
		t.Fatal("advisor was allowed to change routing")
	}
	if out.Missing != Need(DomainRouting, Change) {
		t.Errorf("refusal should name the missing scope, got %s", out.Missing)
	}
	if !strings.Contains(out.Body, "changing routing") {
		t.Errorf("refusal should read as plain language, got: %s", out.Body)
	}
}

func TestGrantAllowsPermittedScope(t *testing.T) {
	out := mustKit(t, reader, writer).Run(context.Background(),
		Call{Tool: "writer", Grant: Assistant})
	if out.Refused || out.Failed {
		t.Fatalf("assistant should be able to change routing, got %+v", out)
	}
}

// Deletion is withheld from assistant deliberately. If that ever changes, it
// should change here first.
func TestAssistantCannotDelete(t *testing.T) {
	k := mustKit(t, eraser)

	if out := k.Run(context.Background(), Call{Tool: "eraser", Grant: Assistant}); !out.Refused {
		t.Error("assistant was allowed to delete")
	}
	if out := k.Run(context.Background(), Call{Tool: "eraser", Grant: Custodian}); out.Refused {
		t.Error("custodian was refused a delete")
	}
}

// Partial access must be reported precisely: a session that can see routing but
// not change it should be told it cannot change, not that it cannot touch
// routing at all.
func TestShortfallNamesOnlyTheMissingAccess(t *testing.T) {
	g := NewGrant("partial", Need(DomainRouting, See))
	if missing := g.Shortfall(Need(DomainRouting, See|Change)); missing != Change {
		t.Fatalf("shortfall should be change alone, got %s", missing)
	}
	if g.Shortfall(Need(DomainRouting, See)) != 0 {
		t.Error("a fully permitted scope should have no shortfall")
	}
}

// Widening must not mutate the grant it came from — an elevation in one session
// must not leak into another that shares a preset.
func TestPlusDoesNotMutateReceiver(t *testing.T) {
	base := NewGrant("base", Need(DomainRouting, See))
	widened := base.Plus(Need(DomainRouting, Drop))

	if base.Permits(Need(DomainRouting, Drop)) {
		t.Fatal("Plus mutated the grant it was called on")
	}
	if !widened.Permits(Need(DomainRouting, Drop)) {
		t.Fatal("Plus did not widen the copy")
	}
	if Advisor.Permits(Need(DomainRouting, Change)) {
		t.Fatal("the Advisor preset was mutated by an earlier test")
	}
	if Advisor.Permits(Need(DomainAgents, Run)) {
		t.Fatal("Advisor can spend model calls on child sessions")
	}
	if !Assistant.Permits(Need(DomainAgents, Run)) {
		t.Fatal("Assistant cannot run bounded child sessions")
	}
}

func TestMinusRemovesAccess(t *testing.T) {
	restricted := Custodian.Minus(Need(DomainWeb, See|Run))
	if restricted.Permits(Need(DomainWeb, See)) {
		t.Error("Minus did not remove web access")
	}
	if !restricted.Permits(Need(DomainRouting, Change)) {
		t.Error("Minus removed more than it was asked to")
	}
}

// A tool the grant cannot run must not be advertised: offering it invites the
// model to build a plan around a capability it does not have.
func TestAvailableHidesUnpermittedTools(t *testing.T) {
	k := mustKit(t, reader, writer, eraser)

	available := k.Available(Advisor)
	if len(available) != 1 || available[0].Name != "reader" {
		t.Fatalf("advisor should see only the reader, saw %v", nameList(available))
	}
	if got := len(k.Available(Assistant)); got != 2 {
		t.Fatalf("assistant should see two tools, saw %d", got)
	}
	if got := len(k.Available(Custodian)); got != 3 {
		t.Fatalf("custodian should see three tools, saw %d", got)
	}
}

// A guard may widen the call's grant. That is how an approval flow works, and
// it must apply to exactly the shortfall and nothing more.
func TestAskFirstGuardWidensOnlyWhatWasMissing(t *testing.T) {
	var askedFor Scope
	k := mustKit(t, writer, eraser).Guarded(
		AskFirst(func(_ context.Context, _ string, missing Scope) (bool, string) {
			askedFor = missing
			return missing.Access == Change, ""
		}))

	if out := k.Run(context.Background(), Call{Tool: "writer", Grant: Advisor}); out.Refused {
		t.Fatal("approved call was still refused")
	}
	if askedFor != Need(DomainRouting, Change) {
		t.Errorf("guard was asked for %s, expected routing:change", askedFor)
	}
	if out := k.Run(context.Background(), Call{Tool: "eraser", Grant: Advisor}); !out.Refused {
		t.Fatal("a declined approval let the call through")
	}
}

// A denial with feedback puts the human's words in front of the model. The
// refusal must stay a refusal — same Missing, same event shape — with the
// reason embedded, or the host's precise-approval UX loses the reply channel.
func TestAskFirstDenialCarriesTheUsersFeedback(t *testing.T) {
	k := mustKit(t, eraser).Guarded(
		AskFirst(func(_ context.Context, _ string, _ Scope) (bool, string) {
			return false, "not during the release freeze, ask me tomorrow"
		}))

	out := k.Run(context.Background(), Call{Tool: "eraser", Grant: Advisor})
	if !out.Refused {
		t.Fatal("a denied call was not refused")
	}
	if out.Missing != Need(DomainRouting, Drop) {
		t.Errorf("refusal lost the missing scope: %s", out.Missing)
	}
	if !strings.Contains(out.Body, "release freeze") {
		t.Errorf("the user's feedback never reached the model: %q", out.Body)
	}
}

// A guard must see refused calls too — they are the audit entries that matter.
func TestRecordGuardSeesRefusals(t *testing.T) {
	var traces []Trace
	k := mustKit(t, writer).Guarded(
		Record(func(_ context.Context, tr Trace) { traces = append(traces, tr) }))

	k.Run(context.Background(), Call{Tool: "writer", Grant: Advisor})
	if len(traces) != 1 {
		t.Fatalf("expected one trace, got %d", len(traces))
	}
	if !traces[0].Refused || traces[0].Missing.Access != Change {
		t.Fatalf("trace lost the refusal detail: %+v", traces[0])
	}
	if traces[0].Grant != "advisor" {
		t.Errorf("trace should name the grant, got %q", traces[0].Grant)
	}
}

// A panicking third-party client must not take down the process the agent is
// embedded in.
func TestPanicIsContainedAndReported(t *testing.T) {
	k := mustKit(t, Tool{
		Name: "boom", Purpose: "explodes", Params: NoParams(),
		Needs: Need(DomainRouting, See),
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			panic("client blew up")
		},
	})

	out := k.Run(context.Background(), Call{Tool: "boom", Grant: Advisor})
	if !out.Failed || !strings.Contains(out.Body, "crashed") {
		t.Fatalf("panic was not reported to the model: %+v", out)
	}
}

func TestLimitDurationStopsASlowTool(t *testing.T) {
	k := mustKit(t, Tool{
		Name: "slow", Purpose: "never finishes", Params: NoParams(),
		Needs: Need(DomainRouting, See),
		Invoke: func(ctx context.Context, _ json.RawMessage) (Output, error) {
			<-ctx.Done()
			return Output{}, ctx.Err()
		},
	}).Guarded(LimitDuration(20 * time.Millisecond))

	out := k.Run(context.Background(), Call{Tool: "slow", Grant: Advisor})
	if !out.Failed || !strings.Contains(out.Body, "too long") {
		t.Fatalf("expected a timeout result, got %+v", out)
	}
}

// A tool waiting on a human is exempt from a machine time limit only when the
// assembly names it; every other tool keeps the guard.
func TestExceptSkipsTheGuardOnlyForNamedTools(t *testing.T) {
	waiting := func(name string) Tool {
		return Tool{
			Name: name, Purpose: "waits a little", Params: NoParams(),
			Needs: Need(DomainRouting, See),
			Invoke: func(ctx context.Context, _ json.RawMessage) (Output, error) {
				select {
				case <-ctx.Done():
					return Output{}, ctx.Err()
				case <-time.After(60 * time.Millisecond):
					return Say("answered"), nil
				}
			},
		}
	}
	k := mustKit(t, waiting("ask"), waiting("slow")).
		Guarded(Except(LimitDuration(10*time.Millisecond), "ask"))

	if out := k.Run(context.Background(), Call{Tool: "ask", Grant: Advisor}); out.Failed || out.Body != "answered" {
		t.Fatalf("the exempt tool was cut off: %+v", out)
	}
	if out := k.Run(context.Background(), Call{Tool: "slow", Grant: Advisor}); !out.Failed || !strings.Contains(out.Body, "too long") {
		t.Fatalf("a tool not named kept running past the limit: %+v", out)
	}
	// The grant check is not a guard: Except cannot bypass it.
	if out := k.Run(context.Background(), Call{Tool: "ask", Grant: Locked}); !out.Refused {
		t.Fatalf("an exempt tool ran without its scope: %+v", out)
	}
}

// The model naming a tool that does not exist is its mistake to recover from,
// and the recovery is easier if it is told what does exist.
func TestUnknownToolListsAlternatives(t *testing.T) {
	out := mustKit(t, reader).Run(context.Background(),
		Call{Tool: "nonesuch", Grant: Advisor})
	if !out.Failed {
		t.Fatal("unknown tool was not reported as a failure")
	}
	if !strings.Contains(out.Body, "reader") {
		t.Errorf("should list available tools, got: %s", out.Body)
	}
}

func TestNewKitRejectsDuplicatesAndInvalidTools(t *testing.T) {
	if _, err := NewKit([]Tool{reader}, []Tool{tool("reader", Need(DomainDocs, See))}); !errors.Is(err, ErrDuplicateTool) {
		t.Errorf("expected ErrDuplicateTool, got %v", err)
	}
	if _, err := NewKit([]Tool{{Name: "x", Purpose: "y"}}); err == nil {
		t.Error("a tool with no Invoke was accepted")
	}
	if _, err := NewKit([]Tool{{Name: "x", Purpose: "y", Invoke: reader.Invoke}}); err == nil {
		t.Error("a tool with no scope was accepted")
	}
}

func TestGrantByNameFailsClosedOnTypo(t *testing.T) {
	if _, err := GrantByName("asistant"); err == nil {
		t.Fatal("a mistyped grant name was accepted")
	}
	for _, name := range GrantNames() {
		if _, err := GrantByName(name); err != nil {
			t.Errorf("preset %q did not resolve: %v", name, err)
		}
	}
}

// The schema handed to the model must reflect what the tool declared.
func TestParamSpecRendersJSONSchema(t *testing.T) {
	spec := Object(
		Text("ref", "the ref").Required(),
		Number("limit", "how many"),
		Choice("driver", "runtime", "js", "lua"),
	)
	var schema struct {
		Type       string `json:"type"`
		Required   []string
		Properties map[string]struct {
			Type string
			Enum []string
		}
	}
	if err := json.Unmarshal(spec.JSONSchema(), &schema); err != nil {
		t.Fatal(err)
	}
	if schema.Type != "object" {
		t.Errorf("type = %q", schema.Type)
	}
	if len(schema.Required) != 1 || schema.Required[0] != "ref" {
		t.Errorf("required = %v", schema.Required)
	}
	if schema.Properties["limit"].Type != "integer" {
		t.Errorf("limit type = %q", schema.Properties["limit"].Type)
	}
	if len(schema.Properties["driver"].Enum) != 2 {
		t.Errorf("driver enum = %v", schema.Properties["driver"].Enum)
	}
}

// The kit-wide output cap is the backstop for the one tool nobody clipped.
// Refusal text must pass untouched — it is the instruction, not data.
func TestLimitOutputClipsResultsButNeverRefusals(t *testing.T) {
	big := Tool{
		Name: "dumper", Purpose: "Dump a lot.", Params: NoParams(),
		Needs: Need(DomainDocs, See),
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			return Say(strings.Repeat("x", 5000)), nil
		},
	}
	var spilled int
	k := mustKit(t, big).Guarded(LimitOutput(100, func(_ context.Context, _ Call, full string) string {
		spilled = len(full)
		return "Full output stashed."
	}))

	out := k.Run(context.Background(), Call{Tool: "dumper", Grant: Advisor})
	if len(out.Body) > 400 {
		t.Fatalf("output not clipped: %d bytes", len(out.Body))
	}
	if !strings.Contains(out.Body, "Output clipped") || !strings.Contains(out.Body, "stashed") {
		t.Fatalf("the model is not told what happened: %q", out.Body)
	}
	if spilled != 5000 {
		t.Fatalf("spill did not receive the full output: %d", spilled)
	}

	// A refusal is longer than 10 bytes, and must survive a 10-byte cap whole.
	tight := mustKit(t, big).Guarded(LimitOutput(10, nil))
	refused := tight.Run(context.Background(), Call{Tool: "dumper", Grant: NewGrant("none")})
	if !refused.Refused || strings.Contains(refused.Body, "Output clipped") {
		t.Fatalf("a refusal was clipped: %q", refused.Body)
	}
}

// The grant rides the call context so a dispatching tool (code mode) can
// authorize nested calls against what THIS call was permitted — including a
// widening applied by an approval guard.
func TestCallGrantRidesTheContext(t *testing.T) {
	var seen Grant
	var present bool
	k := mustKit(t, Tool{
		Name: "dispatcher", Purpose: "dispatches", Params: NoParams(),
		Needs: Need(DomainRouting, See),
		Invoke: func(ctx context.Context, _ json.RawMessage) (Output, error) {
			seen, present = CallGrant(ctx)
			return Say("ok"), nil
		},
	})

	k.Run(context.Background(), Call{Tool: "dispatcher", Grant: Advisor})
	if !present {
		t.Fatal("the call grant was not on the context")
	}
	if !seen.Permits(Need(DomainRouting, See)) || seen.Permits(Need(DomainRouting, Change)) {
		t.Fatalf("the context carried the wrong grant: %s", seen)
	}
	if _, ok := CallGrant(context.Background()); ok {
		t.Fatal("a bare context claimed to carry a grant")
	}
}

// AskCall hands the host the whole call, so it can name what is about to be
// deleted, and its denial reason reaches the model as written.
func TestAskCallSeesTheCallAndPassesTheReasonThrough(t *testing.T) {
	var seen Call
	k := mustKit(t, eraser).Guarded(
		AskCall(func(_ context.Context, call Call, missing Scope) (bool, string) {
			seen = call
			return false, "Nobody answered within five minutes; ask the user whether to try again."
		}))

	out := k.Run(context.Background(), Call{Tool: "eraser", Args: json.RawMessage(`{"id":"x1"}`), Grant: Advisor, CallID: "call-9"})
	if seen.CallID != "call-9" || string(seen.Args) != `{"id":"x1"}` {
		t.Fatalf("guard did not see the call: %+v", seen)
	}
	if !out.Refused || out.Missing != Need(DomainRouting, Drop) {
		t.Fatalf("denial was not a refusal with the missing scope: %+v", out)
	}
	if !strings.Contains(out.Body, "Nobody answered within five minutes") || strings.Contains(out.Body, "The user said") {
		t.Errorf("reason should pass through verbatim, got %q", out.Body)
	}

	approved := mustKit(t, eraser).Guarded(
		AskCall(func(context.Context, Call, Scope) (bool, string) { return true, "" }))
	if out := approved.Run(context.Background(), Call{Tool: "eraser", Grant: Advisor}); out.Refused {
		t.Fatal("approved call was still refused")
	}
}
