package subagents

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

func TestPresetAndResearchGrantContainment(t *testing.T) {
	require.False(t, harness.Advisor.Permits(harness.Need(harness.DomainAgents, harness.Run)))
	require.True(t, harness.Assistant.Permits(harness.Need(harness.DomainAgents, harness.Run)))

	grant := ResearchGrant(harness.Custodian, DefaultResearchGrant)
	require.True(t, grant.Permits(harness.Need(harness.DomainWeb, harness.See|harness.Run)))
	require.True(t, grant.Permits(harness.Need(harness.DomainKnowledge, harness.See)))
	require.False(t, grant.Permits(harness.Need(harness.DomainNotes, harness.Change)))
	require.False(t, grant.Permits(harness.Need(harness.DomainRouting, harness.See)))
	require.False(t, grant.Permits(harness.Need(harness.DomainAgents, harness.Run)))

	parentWithoutWeb := harness.Assistant.Minus(harness.Need(harness.DomainWeb, harness.See|harness.Run))
	require.False(t, ResearchGrant(parentWithoutWeb, DefaultResearchGrant).
		Permits(harness.Need(harness.DomainWeb, harness.See)))
}

func TestDelegateRunsBoundedTasksConcurrentlyAndKeepsInputOrder(t *testing.T) {
	provider := &barrierProvider{
		entered: make(chan struct{}, 3),
		release: make(chan struct{}),
	}
	base := researchKit(t)
	group := newTestGroup(t, provider, base)
	parent, err := harness.NewKit(group.Tools())
	require.NoError(t, err)

	done := make(chan harness.Output, 1)
	go func() {
		done <- parent.Run(t.Context(), harness.Call{
			Tool:  "delegate_research",
			Grant: harness.Assistant,
			Args:  json.RawMessage(`{"tasks":["alpha docs","beta docs","gamma docs"]}`),
		})
	}()
	for range 3 {
		select {
		case <-provider.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("research assignments did not overlap")
		}
	}
	close(provider.release)

	var out harness.Output
	select {
	case out = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("delegate_research did not finish")
	}
	require.False(t, out.Failed, out.Body)
	var body struct {
		Results []Result `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out.Body), &body))
	require.Len(t, body.Results, 3)
	for i, task := range []string{"alpha docs", "beta docs", "gamma docs"} {
		require.Equal(t, i, body.Results[i].Index)
		require.Equal(t, task, body.Results[i].Task)
		require.Equal(t, "report: "+task, body.Results[i].Report)
		require.Equal(t, harness.StopCauseComplete, body.Results[i].Status)
	}

	for _, req := range provider.Requests() {
		require.Equal(t, []string{"docs_read", "web_fetch"}, toolNames(req.Tools))
	}
}

func TestMaxConcurrentBoundsChildSessions(t *testing.T) {
	provider := &barrierProvider{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	group, err := New(Config{
		Provider: provider, Kit: researchKit(t), Ceiling: DefaultResearchGrant,
		Prompt: func(grant harness.Grant) string {
			return harness.BuildPrompt(harness.Brief{Grant: grant, Extra: ChildPrompt})
		},
		Budget:   harness.Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second},
		MaxTasks: 4, MaxConcurrent: 2,
	})
	require.NoError(t, err)
	parent, err := harness.NewKit(group.Tools())
	require.NoError(t, err)
	done := make(chan harness.Output, 1)
	go func() {
		done <- parent.Run(t.Context(), harness.Call{
			Tool: ToolName, Grant: harness.Assistant,
			Args: json.RawMessage(`{"tasks":["one","two","three","four"]}`),
		})
	}()
	for range 2 {
		select {
		case <-provider.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("initial bounded children did not start")
		}
	}
	provider.release <- struct{}{}
	provider.release <- struct{}{}
	for range 2 {
		select {
		case <-provider.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("queued children did not start after capacity opened")
		}
	}
	provider.release <- struct{}{}
	provider.release <- struct{}{}
	select {
	case out := <-done:
		require.False(t, out.Failed, out.Body)
	case <-time.After(2 * time.Second):
		t.Fatal("bounded delegation did not finish")
	}
	require.Equal(t, int32(2), provider.maxActive.Load())
}

func TestChildCannotBeApprovedPastResearchCeiling(t *testing.T) {
	var mutations atomic.Int32
	mutation := harness.Tool{
		Name: "routing_mutate", Purpose: "Mutation probe that must remain unavailable to every research child session.",
		Params: harness.NoParams(), Needs: harness.Need(harness.DomainRouting, harness.Change),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			mutations.Add(1)
			return harness.Say("mutated"), nil
		},
	}
	base, err := harness.NewKit(append(researchTools(), mutation))
	require.NoError(t, err)
	base = base.Guarded(harness.AskFirst(func(context.Context, string, harness.Scope) (bool, string) {
		return true, ""
	}))
	provider := &mutationProbeProvider{}
	group := newTestGroup(t, provider, base)
	parent, err := harness.NewKit(group.Tools())
	require.NoError(t, err)

	out := parent.Run(t.Context(), harness.Call{
		Tool: "delegate_research", Grant: harness.Assistant,
		Args: json.RawMessage(`{"tasks":["probe one","probe two"]}`),
	})
	require.False(t, out.Failed, out.Body)
	require.Zero(t, mutations.Load(), "an approval guard widened a child beyond the cap")
	require.Equal(t, int32(2), provider.refusals.Load())
}

func TestCancellationPreservesCompletedSibling(t *testing.T) {
	provider := &cancelProvider{
		fastDone: make(chan struct{}),
		blocked:  make(chan struct{}),
	}
	group := newTestGroup(t, provider, researchKit(t))
	parent, err := harness.NewKit(group.Tools())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan harness.Output, 1)
	go func() {
		done <- parent.Run(ctx, harness.Call{
			Tool: "delegate_research", Grant: harness.Assistant,
			Args: json.RawMessage(`{"tasks":["fast research","blocked research"]}`),
		})
	}()
	select {
	case <-provider.fastDone:
	case <-time.After(2 * time.Second):
		t.Fatal("fast child did not finish")
	}
	select {
	case <-provider.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked child did not start")
	}
	cancel()

	var out harness.Output
	select {
	case out = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled delegation did not return")
	}
	var body struct {
		Results []Result `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out.Body), &body))
	require.Equal(t, harness.StopCauseComplete, body.Results[0].Status)
	require.Equal(t, "finished evidence", body.Results[0].Report)
	require.Equal(t, harness.StopCauseCanceled, body.Results[1].Status)
}

func TestDelegateValidatesTaskBatch(t *testing.T) {
	group := newTestGroup(t, &barrierProvider{}, researchKit(t))
	parent, err := harness.NewKit(group.Tools())
	require.NoError(t, err)
	for _, raw := range []string{
		`{"tasks":["only one"]}`,
		`{"tasks":["same","same"]}`,
		`{"tasks":["one","two","three","four","five"]}`,
	} {
		out := parent.Run(t.Context(), harness.Call{Tool: "delegate_research", Grant: harness.Assistant, Args: json.RawMessage(raw)})
		require.True(t, out.Failed, raw)
	}
	refused := parent.Run(t.Context(), harness.Call{
		Tool: "delegate_research", Grant: harness.Advisor,
		Args: json.RawMessage(`{"tasks":["one","two"]}`),
	})
	require.True(t, refused.Refused)
}

func newTestGroup(t *testing.T, provider llm.Provider, kit *harness.Kit) *Group {
	t.Helper()
	group, err := New(Config{
		Provider: provider,
		Kit:      kit,
		Ceiling:  DefaultResearchGrant,
		Prompt: func(grant harness.Grant) string {
			return harness.BuildPrompt(harness.Brief{Grant: grant, Extra: ChildPrompt})
		},
		Budget: harness.Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second},
	})
	require.NoError(t, err)
	return group
}

func researchKit(t *testing.T) *harness.Kit {
	t.Helper()
	kit, err := harness.NewKit(researchTools())
	require.NoError(t, err)
	return kit
}

func researchTools() []harness.Tool {
	return []harness.Tool{
		{Name: "docs_read", Purpose: "Read an official documentation page selected by the child research agent.", Params: harness.NoParams(), Needs: harness.Need(harness.DomainDocs, harness.See), Invoke: say("docs")},
		{Name: "web_fetch", Purpose: "Fetch one guarded public web page selected by the child research agent.", Params: harness.NoParams(), Needs: harness.Need(harness.DomainWeb, harness.See|harness.Run), Invoke: say("web")},
	}
}

func say(value string) harness.Invoke {
	return func(context.Context, json.RawMessage) (harness.Output, error) { return harness.Say(value), nil }
}

func toolNames(tools []llm.ToolDef) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

type barrierProvider struct {
	mu        sync.Mutex
	requests  []llm.Request
	entered   chan struct{}
	release   chan struct{}
	active    atomic.Int32
	maxActive atomic.Int32
}

func (p *barrierProvider) Name() string { return "barrier" }
func (p *barrierProvider) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	active := p.active.Add(1)
	defer p.active.Add(-1)
	for {
		maximum := p.maxActive.Load()
		if active <= maximum || p.maxActive.CompareAndSwap(maximum, active) {
			break
		}
	}
	if p.entered != nil {
		p.entered <- struct{}{}
	}
	if p.release != nil {
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	task := req.Messages[0].Text
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Text: "report: " + task}, StopReason: llm.StopEndTurn}, nil
}
func (p *barrierProvider) Requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.Request(nil), p.requests...)
}

type mutationProbeProvider struct{ refusals atomic.Int32 }

func (*mutationProbeProvider) Name() string { return "mutation-probe" }
func (p *mutationProbeProvider) Infer(_ context.Context, req llm.Request) (*llm.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	if len(last.ToolResults) == 0 {
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "mutate", Name: "routing_mutate", Input: json.RawMessage(`{}`)}}},
			StopReason: llm.StopToolUse,
		}, nil
	}
	if last.ToolResults[0].IsError {
		p.refusals.Add(1)
	}
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Text: "reported refusal"}, StopReason: llm.StopEndTurn}, nil
}

type cancelProvider struct {
	fastOnce  sync.Once
	blockOnce sync.Once
	fastDone  chan struct{}
	blocked   chan struct{}
}

func (*cancelProvider) Name() string { return "cancel" }
func (p *cancelProvider) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	switch req.Messages[0].Text {
	case "fast research":
		p.fastOnce.Do(func() { close(p.fastDone) })
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Text: "finished evidence"}, StopReason: llm.StopEndTurn}, nil
	case "blocked research":
		p.blockOnce.Do(func() { close(p.blocked) })
		<-ctx.Done()
		return nil, ctx.Err()
	default:
		return nil, fmt.Errorf("unexpected task")
	}
}

// TestStoppingOneChildLeavesTheBatchUsable is the whole point of per-child
// cancellation: the user stops one assignment, the parent keeps the others,
// and the model is told the stop was an instruction rather than a failure.
func TestStoppingOneChildLeavesTheBatchUsable(t *testing.T) {
	provider := &parentChildProvider{blocked: make(chan struct{})}
	group := newTestGroup(t, provider, researchKit(t))
	parentKit, err := harness.NewKit(researchTools(), group.Tools())
	require.NoError(t, err)

	sess, err := harness.NewSession(t.Context(), harness.Setup{
		Provider: provider, Kit: parentKit, Grant: harness.Assistant,
		Prompt: "you are the parent agent", Logger: quietLogger(),
	}, harness.Budget{MaxIterations: 4, TurnTimeout: 10 * time.Second})
	require.NoError(t, err)
	defer sess.Close()

	starts := make(chan harness.Event, 8)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for ev := range sess.Events() {
			if ev.Type == harness.EventChildStart {
				starts <- ev
			}
			if ev.Type == harness.EventDone {
				return
			}
		}
	}()
	require.NoError(t, sess.Send("research both angles"))

	// Both assignments are visible to the client before either has finished.
	byTask := map[string]string{}
	for range 2 {
		select {
		case ev := <-starts:
			byTask[ev.Text] = ev.Child
		case <-time.After(5 * time.Second):
			t.Fatal("the client was not told about both children")
		}
	}
	require.Len(t, byTask, 2)

	select {
	case <-provider.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked assignment never reached its second step")
	}
	require.NoError(t, sess.CancelChild(byTask["blocked research"]))
	<-drained

	var body BatchResult
	require.NoError(t, json.Unmarshal([]byte(provider.toolResult()), &body))
	require.Len(t, body.Results, 2)
	byIndex := map[string]Result{}
	for _, result := range body.Results {
		byIndex[result.Task] = result
	}

	fast := byIndex["fast research"]
	require.Equal(t, harness.StopCauseComplete, fast.Status)
	require.False(t, fast.StoppedByUser)
	require.Equal(t, "finished evidence", fast.Report)

	stopped := byIndex["blocked research"]
	require.Equal(t, harness.StopCauseCanceled, stopped.Status)
	require.True(t, stopped.StoppedByUser)
	require.Equal(t, byTask["blocked research"], stopped.ChildID)
	require.Contains(t, stopped.Report, "The user stopped this assignment")
	require.Contains(t, stopped.Report, "do not restart it")
	// A stopped child still says what ground it had covered, which is what the
	// parent needs to decide whether it can continue without it.
	require.Contains(t, stopped.Report, "docs_read")

	require.Contains(t, body.Warning, "The user stopped 1 of these assignments")
	require.Contains(t, body.Warning, "ask the user how to proceed")
	require.False(t, provider.toolResultFailed(), "a human stopping one assignment is not a tool failure")
}

// parentChildProvider serves the parent session and both children, routing on
// the child prompt the way a host with one model would.
type parentChildProvider struct {
	mu         sync.Mutex
	result     string
	failed     bool
	blocked    chan struct{}
	blockOnce  sync.Once
	parentTurn atomic.Int32
}

func (*parentChildProvider) Name() string { return "parent-child" }

func (p *parentChildProvider) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	if strings.Contains(req.System, ChildPrompt) {
		return p.child(ctx, req)
	}
	if p.parentTurn.Add(1) == 1 {
		return &llm.Response{
			Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
				ID: "d1", Name: ToolName,
				Input: json.RawMessage(`{"tasks":["fast research","blocked research"]}`),
			}}},
			StopReason: llm.StopToolUse,
		}, nil
	}
	last := req.Messages[len(req.Messages)-1]
	p.mu.Lock()
	p.result, p.failed = last.ToolResults[0].Content, last.ToolResults[0].IsError
	p.mu.Unlock()
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: "synthesized what survived"},
		StopReason: llm.StopEndTurn,
	}, nil
}

func (p *parentChildProvider) child(ctx context.Context, req llm.Request) (*llm.Response, error) {
	switch req.Messages[0].Text {
	case "fast research":
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, Text: "finished evidence"},
			StopReason: llm.StopEndTurn,
		}, nil
	case "blocked research":
		if len(req.Messages[len(req.Messages)-1].ToolResults) == 0 {
			return &llm.Response{
				Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "r1", Name: "docs_read", Input: json.RawMessage(`{}`)},
				}},
				StopReason: llm.StopToolUse,
			}, nil
		}
		p.blockOnce.Do(func() { close(p.blocked) })
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("unexpected assignment %q", req.Messages[0].Text)
}

func (p *parentChildProvider) toolResult() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.result
}

func (p *parentChildProvider) toolResultFailed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failed
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
