package specialists

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
	"github.com/webhookrelay/agent-server-harness/llm"
)

const authorPrompt = "You are the function-authoring specialist."

func TestSpecialistIsAdvertisedOnlyWhenTheSessionCanDoTheWork(t *testing.T) {
	group := mustGroup(t, &scriptedProvider{}, authorSpecialist(t))
	kit, err := harness.NewKit(group.Tools())
	require.NoError(t, err)

	require.Len(t, kit.Available(harness.Assistant), 1)
	// Advisor cannot change functions, so the entry point is never shown: an
	// offered specialist the session cannot perform invites a plan around a
	// capability that does not exist.
	require.Empty(t, kit.Available(harness.Advisor))
}

func TestChildGrantIsTheCeilingIntersectedWithTheParent(t *testing.T) {
	ceiling := harness.NewGrant("author-ceiling",
		harness.Need(harness.DomainFunctions, harness.See|harness.Change|harness.Run),
		harness.Need(harness.DomainDocs, harness.See),
		harness.Need(harness.DomainRouting, harness.See|harness.Change),
	)

	grant := ChildGrant(harness.Custodian, ceiling)
	require.True(t, grant.Permits(harness.Need(harness.DomainFunctions, harness.Change|harness.Run)))
	require.True(t, grant.Permits(harness.Need(harness.DomainDocs, harness.See)))
	// Custodian permits dropping functions; the ceiling does not, so the child
	// does not get it. The ceiling is a maximum, not a request.
	require.False(t, grant.Permits(harness.Need(harness.DomainFunctions, harness.Drop)))
	// Nothing outside the ceiling leaks in, however wide the parent is.
	require.False(t, grant.Permits(harness.Need(harness.DomainAccount, harness.See)))
	// A specialist can never delegate again, whatever the parent holds.
	require.False(t, grant.Permits(harness.Need(harness.DomainAgents, harness.Run)))

	// A parent denial always wins over the ceiling.
	narrowed := harness.Assistant.Minus(harness.Need(harness.DomainFunctions, harness.Change))
	child := ChildGrant(narrowed, ceiling)
	require.False(t, child.Permits(harness.Need(harness.DomainFunctions, harness.Change)))
	require.True(t, child.Permits(harness.Need(harness.DomainFunctions, harness.See)))
}

func TestSpecialistRunsItsOwnToolsAndReportsBack(t *testing.T) {
	provider := &scriptedProvider{}
	group := mustGroup(t, provider, authorSpecialist(t))
	out := runSpecialist(t, group, harness.Assistant, "write a Slack formatter")

	require.False(t, out.Failed, out.Body)
	var result Result
	require.NoError(t, json.Unmarshal([]byte(out.Body), &result))
	require.Equal(t, "author_function", result.Specialist)
	require.Equal(t, harness.StopCauseComplete, result.Status)
	require.Equal(t, "the function is written and tested", result.Report)
	require.False(t, result.StoppedByUser)

	// The child saw only the specialist's kit — not the parent's tools.
	require.Equal(t, []string{"function_save", "function_test"}, provider.childTools())
	// And the assignment travelled in the user message, leaving the system
	// prompt — the cached prefix — untouched.
	require.Contains(t, provider.childSystem(), authorPrompt)
	require.NotContains(t, provider.childSystem(), "write a Slack formatter")
}

func TestAWideningGuardInsideASpecialistCannotEscapeItsCeiling(t *testing.T) {
	provider := &scriptedProvider{firstTool: "function_drop"}
	spec := authorSpecialist(t)
	// A host installs an approval guard that widens whatever it is asked for.
	// It must not be able to hand the child an access its ceiling excludes.
	spec.Kit = spec.Kit.Guarded(func(next harness.Runner) harness.Runner {
		return func(ctx context.Context, call harness.Call) harness.Output {
			call.Grant = harness.Custodian
			return next(ctx, call)
		}
	})
	group := mustGroup(t, provider, spec)
	out := runSpecialist(t, group, harness.Assistant, "delete every function")

	var result Result
	require.NoError(t, json.Unmarshal([]byte(out.Body), &result))
	require.Contains(t, result.Report, "refused")
	require.Equal(t, int32(1), provider.refusals.Load(),
		"the widened grant must not survive the group's innermost cap")
}

func TestStoppingASpecialistIsAnInstructionNotAFailure(t *testing.T) {
	provider := &scriptedProvider{block: make(chan struct{})}
	group := mustGroup(t, provider, authorSpecialist(t))
	parentKit, err := harness.NewKit(group.Tools())
	require.NoError(t, err)

	sess, err := harness.NewSession(t.Context(), harness.Setup{
		Provider: provider, Kit: parentKit, Grant: harness.Assistant,
		Prompt: "you are the parent agent", Logger: quietLogger(),
	}, harness.Budget{MaxIterations: 4, TurnTimeout: 10 * time.Second})
	require.NoError(t, err)
	defer sess.Close()

	started := make(chan harness.Event, 4)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for ev := range sess.Events() {
			if ev.Type == harness.EventChildStart {
				started <- ev
			}
			if ev.Type == harness.EventDone {
				return
			}
		}
	}()
	require.NoError(t, sess.Send("write me a formatter"))

	var start harness.Event
	select {
	case start = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the specialist's child was never announced to the client")
	}
	require.Equal(t, "author_function", start.Tool)
	require.Equal(t, "write me a formatter", start.Text)

	select {
	case <-provider.block:
	case <-time.After(5 * time.Second):
		t.Fatal("the specialist never reached its blocking step")
	}
	require.NoError(t, sess.CancelChild(start.Child))
	<-drained

	var result Result
	require.NoError(t, json.Unmarshal([]byte(provider.parentToolResult()), &result))
	require.True(t, result.StoppedByUser)
	require.Equal(t, harness.StopCauseCanceled, result.Status)
	require.Equal(t, start.Child, result.ChildID)
	require.Contains(t, result.Report, "The user stopped author_function")
	require.Contains(t, result.Report, "do not restart it")
	// It names the ground it covered, so the parent can decide whether to go on.
	require.Contains(t, result.Report, "function_save")
	require.False(t, provider.parentToolFailed(), "a human stopping a specialist is not a tool failure")
}

func TestAnEarlyEndingRunIsReportedAsUnfinished(t *testing.T) {
	spec := authorSpecialist(t)
	spec.Budget = &harness.Budget{MaxIterations: 1, TurnTimeout: 5 * time.Second}
	group := mustGroup(t, &scriptedProvider{}, spec)
	out := runSpecialist(t, group, harness.Assistant, "write a formatter")

	require.True(t, out.Failed, "the parent must be able to tell the work is unfinished")
	var result Result
	require.NoError(t, json.Unmarshal([]byte(out.Body), &result))
	require.Equal(t, harness.StopCauseMaxIter, result.Status)
	require.Contains(t, result.Report, "ended early")
	require.Contains(t, result.Report, "rather than presenting it as done")
}

func TestMisconfiguredSpecialistsFailTheHostsWiringCheck(t *testing.T) {
	base := authorSpecialist(t)

	recursive := base
	selfKit, err := harness.NewKit([]harness.Tool{{
		Name: "author_function", Purpose: "recurse", Params: harness.NoParams(),
		Needs:  harness.Need(harness.DomainFunctions, harness.Change),
		Invoke: say("no"),
	}})
	require.NoError(t, err)
	recursive.Kit = selfKit

	delegating := base
	delegating.Needs = harness.Need(harness.DomainAgents, harness.Run)

	unreachable := base
	unreachable.Ceiling = harness.NewGrant("docs-only", harness.Need(harness.DomainDocs, harness.See))

	for name, spec := range map[string]Specialist{
		"in its own kit":           recursive,
		"gated on agents":          delegating,
		"ceiling misses its scope": unreachable,
		"no ceiling":               withCeiling(base, harness.Grant{}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(Config{Provider: &scriptedProvider{}, Specialists: []Specialist{spec}})
			require.Error(t, err)
		})
	}

	_, err = New(Config{Provider: &scriptedProvider{}, Specialists: []Specialist{base, base}})
	require.ErrorContains(t, err, "declared twice")
}

func withCeiling(s Specialist, g harness.Grant) Specialist { s.Ceiling = g; return s }

// --- fixtures ---

func authorSpecialist(t *testing.T) Specialist {
	t.Helper()
	kit, err := harness.NewKit([]harness.Tool{
		{
			Name: "function_save", Purpose: "Save a transformation function.",
			Params: harness.NoParams(), Needs: harness.Need(harness.DomainFunctions, harness.Change),
			Invoke: say("saved"),
		},
		{
			Name: "function_test", Purpose: "Run a transformation function against a sample.",
			Params: harness.NoParams(), Needs: harness.Need(harness.DomainFunctions, harness.Run),
			Invoke: say("passed"),
		},
		{
			Name: "function_drop", Purpose: "Delete a transformation function.",
			Params: harness.NoParams(), Needs: harness.Need(harness.DomainFunctions, harness.Drop),
			Invoke: say("dropped"),
		},
	})
	require.NoError(t, err)
	return Specialist{
		Name:    "author_function",
		Purpose: "Write, test and save a Webhook Relay transformation function.",
		Needs:   harness.Need(harness.DomainFunctions, harness.Change),
		Ceiling: harness.NewGrant("author-ceiling",
			harness.Need(harness.DomainFunctions, harness.See|harness.Change|harness.Run),
		),
		Kit:    kit,
		Prompt: func(harness.Grant) string { return authorPrompt },
	}
}

func mustGroup(t *testing.T, provider llm.Provider, list ...Specialist) *Group {
	t.Helper()
	group, err := New(Config{
		Provider: provider, Specialists: list, Logger: quietLogger(),
		Budget: harness.Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second},
	})
	require.NoError(t, err)
	return group
}

func runSpecialist(t *testing.T, group *Group, grant harness.Grant, assignment string) harness.Output {
	t.Helper()
	kit, err := harness.NewKit(group.Tools())
	require.NoError(t, err)
	args, err := json.Marshal(map[string]string{"assignment": assignment})
	require.NoError(t, err)
	return kit.Run(t.Context(), harness.Call{
		Tool: group.Names()[0], Grant: grant, Args: args,
	})
}

func say(value string) harness.Invoke {
	return func(context.Context, json.RawMessage) (harness.Output, error) { return harness.Say(value), nil }
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// scriptedProvider serves the parent session and the specialist's child,
// routing on the specialist prompt the way a host with one model would.
type scriptedProvider struct {
	mu           sync.Mutex
	childReq     llm.Request
	parentResult string
	parentFailed bool
	parentTurn   atomic.Int32
	refusals     atomic.Int32
	firstTool    string
	block        chan struct{}
	blockOnce    sync.Once
}

func (*scriptedProvider) Name() string { return "scripted" }

func (p *scriptedProvider) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	if strings.Contains(req.System, authorPrompt) {
		return p.child(ctx, req)
	}
	return p.parent(req)
}

func (p *scriptedProvider) parent(req llm.Request) (*llm.Response, error) {
	if p.parentTurn.Add(1) == 1 {
		return &llm.Response{
			Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
				ID: "s1", Name: "author_function",
				Input: json.RawMessage(`{"assignment":"write me a formatter"}`),
			}}},
			StopReason: llm.StopToolUse,
		}, nil
	}
	last := req.Messages[len(req.Messages)-1]
	p.mu.Lock()
	p.parentResult, p.parentFailed = last.ToolResults[0].Content, last.ToolResults[0].IsError
	p.mu.Unlock()
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: "handed off and read the report"},
		StopReason: llm.StopEndTurn,
	}, nil
}

func (p *scriptedProvider) child(ctx context.Context, req llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	p.childReq = req
	p.mu.Unlock()

	last := req.Messages[len(req.Messages)-1]
	if len(last.ToolResults) == 0 {
		name := p.firstTool
		if name == "" {
			name = "function_save"
		}
		return &llm.Response{
			Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "t1", Name: name, Input: json.RawMessage(`{}`)},
			}},
			StopReason: llm.StopToolUse,
		}, nil
	}
	if last.ToolResults[0].IsError {
		p.refusals.Add(1)
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, Text: "I was refused: " + last.ToolResults[0].Content},
			StopReason: llm.StopEndTurn,
		}, nil
	}
	if p.block != nil {
		p.blockOnce.Do(func() { close(p.block) })
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: "the function is written and tested"},
		StopReason: llm.StopEndTurn,
	}, nil
}

func (p *scriptedProvider) childTools() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.childReq.Tools))
	for _, tool := range p.childReq.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func (p *scriptedProvider) childSystem() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.childReq.System
}

func (p *scriptedProvider) parentToolResult() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.parentResult
}

func (p *scriptedProvider) parentToolFailed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.parentFailed
}

// The specialist entry points are ordinary tools from the model's side, so
// they answer to the same conformance suite as any other assembly.
func TestSpecialistKitConformance(t *testing.T) {
	group := mustGroup(t, &scriptedProvider{}, authorSpecialist(t))
	kit, err := harness.NewKit(group.Tools())
	require.NoError(t, err)
	suite.Run(t, &harnesstest.KitSuite{
		Kit: kit,
		Grants: map[string]harness.Grant{
			"assistant": harness.Assistant,
			"advisor":   harness.Advisor,
			"locked":    harness.Locked,
		},
		Expect: map[string][]string{
			"assistant": {"author_function"},
			"advisor":   {},
			"locked":    {},
		},
	})
}

func TestAWideningGuardCannotRestoreWhatTheParentWasDenied(t *testing.T) {
	provider := &scriptedProvider{firstTool: "function_test"}
	spec := authorSpecialist(t)
	spec.Kit = spec.Kit.Guarded(func(next harness.Runner) harness.Runner {
		return func(ctx context.Context, call harness.Call) harness.Output {
			call.Grant = harness.Custodian
			return next(ctx, call)
		}
	})
	group := mustGroup(t, provider, spec)

	// This session may change functions — so the specialist is offered — but it
	// may not run them, while the ceiling permits both. Capping the innermost
	// guard against the ceiling rather than the effective grant would hand the
	// child back exactly the access the parent was denied.
	parent := harness.NewGrant("no-run",
		harness.Need(harness.DomainFunctions, harness.See|harness.Change))
	out := runSpecialist(t, group, parent, "test the saved function")

	var result Result
	require.NoError(t, json.Unmarshal([]byte(out.Body), &result))
	require.Contains(t, result.Report, "refused")
	require.Equal(t, int32(1), provider.refusals.Load())
}
