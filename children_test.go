package harness

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// childTool stands in for any tool that runs sub-agent sessions. It registers
// one child, reports a little activity, then waits to be stopped — the shape
// subagents has, without the model.
func childTool(started chan<- *Child, reported <-chan Event) Tool {
	return Tool{
		Name:    "delegate",
		Purpose: "Run a research assignment as a sub-agent session.",
		Params:  NoParams(),
		Needs:   Need(DomainAgents, Run),
		Invoke: func(ctx context.Context, _ json.RawMessage) (Output, error) {
			child := StartChild(ctx, "investigate the failing deliveries")
			started <- child
			for {
				select {
				case ev := <-reported:
					child.Report(ev)
				case <-child.Done():
					child.Finish(StopCauseCanceled, UsageTotals{CacheRead: 900, InputTokens: 1000})
					return Say("stopped"), nil
				case <-ctx.Done():
					child.Finish(StopCauseCanceled, UsageTotals{})
					return Say("cancelled"), nil
				}
			}
		},
	}
}

func TestChildIsVisibleAndCancellableFromTheHost(t *testing.T) {
	started := make(chan *Child, 1)
	reported := make(chan Event, 4)
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("c1", "delegate", `{}`),
		textTurn("the assignment was stopped, so I only have partial evidence"),
	}}

	sess, err := NewSession(t.Context(), Setup{
		Provider: prov, Kit: mustKit(t, childTool(started, reported)),
		Grant: Assistant, Prompt: "you are a test agent", Logger: quietLogger(),
	}, Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second})
	require.NoError(t, err)
	defer sess.Close()

	events := make(chan Event, 64)
	go func() {
		defer close(events)
		for ev := range sess.Events() {
			events <- ev
			if ev.Type == EventDone {
				return
			}
		}
	}()
	require.NoError(t, sess.Send("look into the failures"))

	var child *Child
	select {
	case child = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the child never started")
	}

	// Visible immediately, with the parent call it belongs to.
	live := sess.Children()
	require.Len(t, live, 1)
	require.Equal(t, child.ID(), live[0].ID)
	require.Equal(t, "investigate the failing deliveries", live[0].Task)
	require.Equal(t, "delegate", live[0].Tool)
	require.Equal(t, "c1", live[0].CallID)
	require.False(t, live[0].Stopping)

	// Activity from the child updates the snapshot a late client would poll.
	reported <- Event{Type: EventToolCall, Tool: "web_fetch"}
	require.Eventually(t, func() bool {
		live := sess.Children()
		return len(live) == 1 && live[0].Activity == "calling web_fetch"
	}, 2*time.Second, 10*time.Millisecond)

	require.ErrorIs(t, sess.CancelChild("child-404"), ErrNoSuchChild)
	require.NoError(t, sess.CancelChild(child.ID()))
	require.True(t, child.Stopping())

	var seen []Event
	for ev := range events {
		seen = append(seen, ev)
	}

	// The turn itself completed: stopping one child does not end the turn.
	require.Equal(t, StopCauseComplete, lastEvent(seen).Reason)

	start := findEvent(t, seen, EventChildStart)
	require.Equal(t, child.ID(), start.Child)
	require.Equal(t, "c1", start.CallID)
	require.Equal(t, "investigate the failing deliveries", start.Text)

	forwarded := findEvent(t, seen, EventToolCall, "web_fetch")
	require.Equal(t, child.ID(), forwarded.Child, "a child's tool call must not be attributed to its parent")

	finished := findEvent(t, seen, EventChildDone)
	require.Equal(t, child.ID(), finished.Child)
	require.Equal(t, StopCauseCanceled, finished.Reason)
	require.NotNil(t, finished.Usage)
	require.Equal(t, 900, finished.Usage.CacheRead, "cache attribution reaches the client per child")

	// Deregistered once finished, and the parent's own events stay untagged.
	require.Empty(t, sess.Children())
	require.Empty(t, findEvent(t, seen, EventDone).Child)
}

func TestChildSessionInheritsParentToolInputRedaction(t *testing.T) {
	const secret = "child-secret"
	var executed json.RawMessage
	var events []Event
	var checkpoints [][]llm.Message
	redactor := func(_ string, _ json.RawMessage) json.RawMessage {
		return json.RawMessage(`{"api_key":"[REDACTED]"}`)
	}
	registry := newChildRegistry()
	ctx := withChildHost(t.Context(), &childHost{
		registry: registry,
		emit: func(event Event) {
			events = append(events, event)
		},
		redactToolInput: redactor,
	})
	child := StartChild(ctx, "store a child credential")
	tool := Tool{
		Name: "credential_write", Purpose: "Store a credential.", Params: NoParams(),
		Needs: Need(DomainDocs, See),
		Invoke: func(_ context.Context, input json.RawMessage) (Output, error) {
			executed = append(json.RawMessage(nil), input...)
			return Say("stored"), nil
		},
	}
	provider := &fakeProvider{turns: []*llm.Response{
		toolTurn("child-call", tool.Name, `{"api_key":"`+secret+`"}`),
		textTurn("done"),
	}}
	report := child.Run(t.Context(), Setup{
		Provider: provider, Kit: mustKit(t, tool), Grant: Advisor,
		Prompt: "you are a child", Logger: quietLogger(),
		OnCheckpoint: func(_ context.Context, history []llm.Message) error {
			checkpoints = append(checkpoints, history)
			return nil
		},
	}, Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second}, "store it")
	child.Finish(report.Status, report.Usage)

	require.Equal(t, StopCauseComplete, report.Status)
	require.Contains(t, string(executed), secret, "the child tool must receive its original input")
	toolEvent := findEvent(t, events, EventToolCall, tool.Name)
	require.NotContains(t, string(toolEvent.Input), secret)
	require.JSONEq(t, `{"api_key":"[REDACTED]"}`, string(toolEvent.Input))
	for _, checkpoint := range checkpoints {
		encoded, err := json.Marshal(checkpoint)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), secret)
	}
	for _, request := range provider.seen[1:] {
		for _, message := range request.Messages {
			for _, call := range message.ToolCalls {
				require.NotContains(t, string(call.Input), secret)
			}
		}
	}
}

func TestChildEventsThatWouldMisleadAHostAreNotForwarded(t *testing.T) {
	started := make(chan *Child, 1)
	reported := make(chan Event, 4)
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("c1", "delegate", `{}`),
		textTurn("done"),
	}}

	sess, err := NewSession(t.Context(), Setup{
		Provider: prov, Kit: mustKit(t, childTool(started, reported)),
		Grant: Assistant, Prompt: "you are a test agent", Logger: quietLogger(),
	}, Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second})
	require.NoError(t, err)
	defer sess.Close()

	events := make(chan Event, 64)
	go func() {
		defer close(events)
		for ev := range sess.Events() {
			events <- ev
			if ev.Type == EventDone {
				return
			}
		}
	}()
	require.NoError(t, sess.Send("look into the failures"))

	child := <-started
	// A child's own end-of-turn and streamed fragments must not reach the host:
	// one would read as the parent turn ending, the other is interleaved noise.
	reported <- Event{Type: EventDone, Reason: StopCauseComplete}
	reported <- Event{Type: EventTextDelta, Text: "frag"}
	reported <- Event{Type: EventText, Text: "the child's finding"}
	require.Eventually(t, func() bool {
		live := sess.Children()
		return len(live) == 1 && live[0].Activity == "the child's finding"
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, sess.CancelChild(child.ID()))

	var seen []Event
	for ev := range events {
		seen = append(seen, ev)
	}

	dones, deltas := 0, 0
	for _, ev := range seen {
		if ev.Type == EventDone {
			dones++
		}
		if ev.Type == EventTextDelta {
			deltas++
		}
	}
	require.Equal(t, 1, dones, "only the parent turn may emit EventDone")
	require.Zero(t, deltas)
	require.Equal(t, child.ID(), findEvent(t, seen, EventText, "the child's finding").Child)
}

func TestEndingTheParentTurnReleasesEveryChild(t *testing.T) {
	started := make(chan *Child, 1)
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("c1", "delegate", `{}`),
		textTurn("done"),
	}}

	sess, err := NewSession(t.Context(), Setup{
		Provider: prov, Kit: mustKit(t, childTool(started, make(chan Event))),
		Grant: Assistant, Prompt: "you are a test agent", Logger: quietLogger(),
	}, Budget{MaxIterations: 4, TurnTimeout: 5 * time.Second})
	require.NoError(t, err)
	defer sess.Close()

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for ev := range sess.Events() {
			if ev.Type == EventDone {
				return
			}
		}
	}()
	require.NoError(t, sess.Send("look into the failures"))
	child := <-started

	require.NoError(t, sess.CancelTurn())
	<-drained

	// The tool saw its own ctx die and unwound, so nothing is left registered.
	require.Empty(t, sess.Children())
	// A turn-wide cancel is not the user singling this assignment out, and the
	// agent is told the difference.
	require.False(t, child.Stopping())
	require.ErrorIs(t, sess.CancelChild(child.ID()), ErrNoSuchChild)
}

func TestRegistryIsEmptyBetweenTurnsEvenIfAToolLeaksAChild(t *testing.T) {
	registry := newChildRegistry()
	leaked := &Child{task: "never finished", done: make(chan struct{})}
	registry.add(leaked)
	require.Len(t, registry.statuses(), 1)

	registry.releaseAll()

	require.Empty(t, registry.statuses())
	require.False(t, leaked.Stopping(), "a turn ending is not a user stopping this assignment")
	select {
	case <-leaked.Done():
	default:
		t.Fatal("a leaked child was left waiting on a signal that can never arrive")
	}
}

func TestStartChildOutsideASessionIsInert(t *testing.T) {
	child := StartChild(context.Background(), "orphan assignment")
	require.NotEmpty(t, child.ID())
	require.False(t, child.Stopping())
	child.Report(Event{Type: EventToolCall, Tool: "web_fetch"})
	child.Finish(StopCauseComplete, UsageTotals{})
	child.Finish(StopCauseComplete, UsageTotals{}) // idempotent

	select {
	case <-child.Done():
		t.Fatal("a detached child must never report itself stopped")
	default:
	}
}

func findEvent(t *testing.T, events []Event, kind EventType, tool ...string) Event {
	t.Helper()
	for _, ev := range events {
		if ev.Type != kind {
			continue
		}
		if len(tool) > 0 && ev.Tool != tool[0] && ev.Text != tool[0] {
			continue
		}
		return ev
	}
	t.Fatalf("no %s event%v in %d events", kind, tool, len(events))
	return Event{}
}
