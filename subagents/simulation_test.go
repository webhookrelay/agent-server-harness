package subagents

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

// Three independent two-stage investigations take six inference stages when
// serialized. Delegation puts the three first stages in one wave and the three
// final stages in a second wave, reducing the critical path from six to two.
func TestSimulationDelegationCutsTheResearchCriticalPath(t *testing.T) {
	provider := &waveProvider{
		firstEntered:  make(chan struct{}, 3),
		firstRelease:  make(chan struct{}),
		secondEntered: make(chan struct{}, 3),
		secondRelease: make(chan struct{}),
	}
	read := harness.Tool{
		Name: "sim_read", Purpose: "Read the simulated document assigned to this child research session.",
		Params: harness.NoParams(), Needs: harness.Need(harness.DomainKnowledge, harness.See),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			return harness.Say("simulated evidence"), nil
		},
	}
	base, err := harness.NewKit([]harness.Tool{read})
	require.NoError(t, err)
	group, err := New(Config{
		Provider: provider, Kit: base, Ceiling: DefaultResearchGrant,
		Prompt: func(harness.Grant) string { return "child simulation" },
		Budget: harness.Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second},
		Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	parent, err := harness.NewKit(group.Tools())
	require.NoError(t, err)

	done := make(chan harness.Output, 1)
	go func() {
		done <- parent.Run(t.Context(), harness.Call{
			Tool: ToolName, Grant: harness.Assistant,
			Args: json.RawMessage(`{"tasks":["research Stripe","research GitHub","research Shopify"]}`),
		})
	}()
	waitForSignals(t, provider.firstEntered, 3)
	close(provider.firstRelease)
	waitForSignals(t, provider.secondEntered, 3)
	close(provider.secondRelease)

	var out harness.Output
	select {
	case out = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("delegated simulation did not finish")
	}
	require.False(t, out.Failed, out.Body)
	var batch BatchResult
	require.NoError(t, json.Unmarshal([]byte(out.Body), &batch))
	require.Len(t, batch.Results, 3)
	require.Equal(t, int32(3), provider.maxActive.Load())
	require.Equal(t, int32(6), provider.calls.Load())

	const delegatedCriticalPath = 2
	serialCriticalPath := int(provider.calls.Load())
	require.Less(t, delegatedCriticalPath, serialCriticalPath)
	t.Logf("simulated inference critical path: delegated=%d stages, serial=%d stages (%.1fx shorter)",
		delegatedCriticalPath, serialCriticalPath, float64(serialCriticalPath)/delegatedCriticalPath)
}

// A human steer must cancel the old delegated batch, retain its completed
// sibling, and issue replacement orders in the same parent conversation.
func TestSimulationCancelMidwayThenResumeWithNewOrders(t *testing.T) {
	provider := &steerProvider{
		oldBlocked: make(chan struct{}),
		childCalls: map[string]int{},
	}
	oldComplete := make(chan struct{})
	var oldCompleteOnce sync.Once
	base, err := harness.NewKit(researchTools())
	require.NoError(t, err)
	group, err := New(Config{
		Provider: provider, Kit: base, Ceiling: DefaultResearchGrant,
		Prompt: func(harness.Grant) string { return steerChildPrompt },
		Budget: harness.Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second},
		OnTaskComplete: func(result Result) {
			if result.Task == oldInventoryTask && result.Status == harness.StopCauseComplete {
				oldCompleteOnce.Do(func() { close(oldComplete) })
			}
		},
	})
	require.NoError(t, err)
	parent, err := harness.NewKit(group.Tools())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	session, err := harness.NewSession(ctx, harness.Setup{
		Provider: provider, Kit: parent, Grant: harness.Assistant,
		Prompt: steerParentPrompt, Logger: slog.New(slog.DiscardHandler),
	}, harness.Budget{MaxIterations: 6, TurnTimeout: 5 * time.Second})
	require.NoError(t, err)
	defer session.Close()
	require.NoError(t, session.Send("research the old orders"))

	select {
	case <-oldComplete:
	case <-time.After(2 * time.Second):
		t.Fatal("the completed old-order sibling was not recorded")
	}
	select {
	case <-provider.oldBlocked:
	case <-time.After(2 * time.Second):
		t.Fatal("the second old-order child never reached its cancellable work")
	}
	require.NoError(t, session.Steer(newOrdersInstruction))

	var done []harness.Event
	for event := range session.Events() {
		if event.Type == harness.EventDone {
			done = append(done, event)
			if len(done) == 2 {
				break
			}
		}
	}
	require.Equal(t, harness.StopCauseCanceled, done[0].Reason)
	require.Equal(t, harness.StopCauseComplete, done[1].Reason)

	requests, childCalls := provider.snapshot()
	require.Len(t, requests, 3, "parent should plan once, accept the steer, then synthesize")
	require.Equal(t, 1, childCalls[oldInventoryTask])
	require.Equal(t, 1, childCalls[oldPricingTask])
	require.Equal(t, 1, childCalls[newOrder1001Task])
	require.Equal(t, 1, childCalls[newOrder1002Task])

	steered := requests[1].Messages
	require.True(t, messagesContainText(steered, newOrdersInstruction), "the replacement orders were not sent to the parent")
	require.True(t, resultsContain(steered, "old inventory evidence"), "completed old-order research was lost")
	require.True(t, resultsContain(steered, `"status": "canceled"`), "the interrupted sibling was not marked canceled")
	require.Contains(t, requests[2].Messages[len(requests[2].Messages)-1].ToolResults[0].Content, "new order 1001 evidence")
	require.Contains(t, requests[2].Messages[len(requests[2].Messages)-1].ToolResults[0].Content, "new order 1002 evidence")
}

func TestTaskCompletionObserverCannotCrashDelegation(t *testing.T) {
	group, err := New(Config{
		Provider: &barrierProvider{}, Kit: researchKit(t), Ceiling: DefaultResearchGrant,
		Prompt:         func(harness.Grant) string { return "child" },
		OnTaskComplete: func(Result) { panic("telemetry failed") },
		Logger:         slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	parent, err := harness.NewKit(group.Tools())
	require.NoError(t, err)
	out := parent.Run(t.Context(), harness.Call{
		Tool: ToolName, Grant: harness.Assistant,
		Args: json.RawMessage(`{"tasks":["one","two"]}`),
	})
	require.False(t, out.Failed, out.Body)
}

type waveProvider struct {
	firstEntered, firstRelease   chan struct{}
	secondEntered, secondRelease chan struct{}
	active, maxActive, calls     atomic.Int32
}

func (*waveProvider) Name() string { return "wave-simulation" }

func (p *waveProvider) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	p.calls.Add(1)
	active := p.active.Add(1)
	defer p.active.Add(-1)
	updateMaximum(&p.maxActive, active)
	last := req.Messages[len(req.Messages)-1]
	if len(last.ToolResults) == 0 {
		p.firstEntered <- struct{}{}
		select {
		case <-p.firstRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &llm.Response{
			Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
				ID: "read", Name: "sim_read", Input: json.RawMessage(`{}`),
			}}},
			StopReason: llm.StopToolUse,
		}, nil
	}
	p.secondEntered <- struct{}{}
	select {
	case <-p.secondRelease:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: "sourced report for " + req.Messages[0].Text},
		StopReason: llm.StopEndTurn,
	}, nil
}

const (
	steerParentPrompt    = "parent steering simulation"
	steerChildPrompt     = "child steering simulation"
	oldInventoryTask     = "research old-order inventory"
	oldPricingTask       = "research old-order pricing"
	newOrder1001Task     = "research new order 1001"
	newOrder1002Task     = "research new order 1002"
	newOrdersInstruction = "cancel the old batch; research new orders 1001 and 1002 instead"
)

type steerProvider struct {
	parentCalls atomic.Int32
	oldOnce     sync.Once
	oldBlocked  chan struct{}
	mu          sync.Mutex
	parentReqs  []llm.Request
	childCalls  map[string]int
}

func (*steerProvider) Name() string { return "steer-simulation" }

func (p *steerProvider) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	if req.System == steerChildPrompt {
		task := req.Messages[0].Text
		p.mu.Lock()
		p.childCalls[task]++
		p.mu.Unlock()
		switch task {
		case oldInventoryTask:
			return simulationText("old inventory evidence"), nil
		case oldPricingTask:
			p.oldOnce.Do(func() { close(p.oldBlocked) })
			<-ctx.Done()
			return nil, ctx.Err()
		case newOrder1001Task:
			return simulationText("new order 1001 evidence"), nil
		case newOrder1002Task:
			return simulationText("new order 1002 evidence"), nil
		default:
			return nil, fmt.Errorf("unexpected child task %q", task)
		}
	}

	p.mu.Lock()
	p.parentReqs = append(p.parentReqs, req)
	p.mu.Unlock()
	switch p.parentCalls.Add(1) {
	case 1:
		return simulationToolCall("old-batch", `{"tasks":["`+oldInventoryTask+`","`+oldPricingTask+`"]}`), nil
	case 2:
		return simulationToolCall("new-batch", `{"tasks":["`+newOrder1001Task+`","`+newOrder1002Task+`"]}`), nil
	case 3:
		return simulationText("finished the replacement orders using the retained partial result"), nil
	default:
		return nil, fmt.Errorf("unexpected parent inference")
	}
}

func (p *steerProvider) snapshot() ([]llm.Request, map[string]int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	requests := append([]llm.Request(nil), p.parentReqs...)
	calls := make(map[string]int, len(p.childCalls))
	for task, count := range p.childCalls {
		calls[task] = count
	}
	return requests, calls
}

func simulationToolCall(id, args string) *llm.Response {
	return &llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
			ID: id, Name: ToolName, Input: json.RawMessage(args),
		}}},
		StopReason: llm.StopToolUse,
	}
}

func simulationText(text string) *llm.Response {
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Text: text}, StopReason: llm.StopEndTurn}
}

func waitForSignals(t *testing.T, signals <-chan struct{}, count int) {
	t.Helper()
	for range count {
		select {
		case <-signals:
		case <-time.After(2 * time.Second):
			t.Fatalf("received fewer than %d concurrent simulation signals", count)
		}
	}
}

func updateMaximum(maximum *atomic.Int32, value int32) {
	for {
		current := maximum.Load()
		if value <= current || maximum.CompareAndSwap(current, value) {
			return
		}
	}
}

func messagesContainText(messages []llm.Message, text string) bool {
	for _, message := range messages {
		if message.Text == text {
			return true
		}
	}
	return false
}

func resultsContain(messages []llm.Message, text string) bool {
	for _, message := range messages {
		for _, result := range message.ToolResults {
			if strings.Contains(result.Content, text) {
				return true
			}
		}
	}
	return false
}
