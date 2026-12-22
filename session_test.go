package harness

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// fakeProvider replays a scripted sequence of turns. The loop's behaviour is
// what these tests assert; the model is a seam, so it is faked rather than
// called.
type fakeProvider struct {
	mu    sync.Mutex
	turns []*llm.Response
	err   error
	calls int
	// seen records the request of every call, so a test can assert on what the
	// loop actually sent back.
	seen []llm.Request
	info llm.ModelInfo
}

type timedStreamer struct{}

func (*timedStreamer) Name() string { return "timed-streamer" }
func (p *timedStreamer) Infer(ctx context.Context, req llm.Request) (*llm.Response, error) {
	return p.InferStream(ctx, req, nil)
}
func (*timedStreamer) InferStream(_ context.Context, _ llm.Request, onDelta func(string)) (*llm.Response, error) {
	if onDelta != nil {
		onDelta("done")
	}
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: "done"},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
		Timing:     llm.Timing{HasTTFT: true},
	}, nil
}

func (f *fakeProvider) Name() string { return "fake" }

func (f *fakeProvider) ModelInfo() llm.ModelInfo { return f.info }

func (f *fakeProvider) Infer(_ context.Context, req llm.Request) (*llm.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, req)
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if len(f.turns) == 0 {
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, Text: "done"},
			StopReason: llm.StopEndTurn,
		}, nil
	}
	turn := f.turns[0]
	f.turns = f.turns[1:]
	return turn, nil
}

func textTurn(s string) *llm.Response {
	return &llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Text: s},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
	}
}

func toolTurn(id, name, rawArgs string) *llm.Response {
	return &llm.Response{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{
				{ID: id, Name: name, Input: json.RawMessage(rawArgs)},
			},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
	}
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func runTurn(t *testing.T, setup Setup, budget Budget, prompt string) []Event {
	t.Helper()
	if setup.Logger == nil {
		setup.Logger = quietLogger()
	}
	if setup.Prompt == "" {
		setup.Prompt = "you are a test agent"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := NewSession(ctx, setup, budget)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if err := sess.Send(prompt); err != nil {
		t.Fatalf("Send: %v", err)
	}

	var events []Event
	for ev := range sess.Events() {
		events = append(events, ev)
		if ev.Type == EventDone {
			break
		}
	}
	return events
}

func lastEvent(events []Event) Event {
	if len(events) == 0 {
		return Event{}
	}
	return events[len(events)-1]
}

func TestSessionCompletesASimpleTurn(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("hello")}}
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
	}, DefaultBudget(), "hi")

	done := lastEvent(events)
	if done.Type != EventDone || done.Reason != StopCauseComplete {
		t.Fatalf("expected a clean finish, got %+v", done)
	}
	if !hasText(events, "hello") {
		t.Error("assistant text was not emitted")
	}
}

func TestSessionRunsToolsAndFeedsResultsBack(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("call-1", "reader", `{}`),
		textTurn("the answer"),
	}}
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
	}, DefaultBudget(), "look something up")

	if !hasType(events, EventToolCall) || !hasType(events, EventToolResult) {
		t.Fatalf("expected tool call and result events, got %v", types(events))
	}

	// The second request must carry the tool result, in one user message.
	if len(prov.seen) < 2 {
		t.Fatalf("expected two inference calls, got %d", len(prov.seen))
	}
	second := prov.seen[1]
	last := second.Messages[len(second.Messages)-1]
	if last.Role != llm.RoleUser || len(last.ToolResults) != 1 {
		t.Fatalf("tool result was not returned as a single user message: %+v", last)
	}
	if last.ToolResults[0].CallID != "call-1" {
		t.Errorf("tool result lost its call id: %+v", last.ToolResults[0])
	}
}

func TestSessionRedactsToolInputOutsideRequiredProviderReplay(t *testing.T) {
	const secret = "sk-sensitive"
	var executed json.RawMessage
	tool := Tool{
		Name: "credential_write", Purpose: "Store a credential.", Params: NoParams(),
		Needs: Need(DomainDocs, See),
		Invoke: func(_ context.Context, input json.RawMessage) (Output, error) {
			executed = append(json.RawMessage(nil), input...)
			return Say("stored"), nil
		},
	}
	var checkpoints [][]llm.Message
	var finalHistory []llm.Message
	opaque := map[string]any{"provider_tool_input": secret}
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("call-1", tool.Name, `{"api_key":"`+secret+`","name":"primary"}`),
		textTurn("done"),
	}}
	prov.turns[0].Message.Opaque = opaque
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, tool), Grant: Advisor,
		RedactToolInput: func(_ string, _ json.RawMessage) json.RawMessage {
			return json.RawMessage(`{"api_key":"[REDACTED]","name":"primary"}`)
		},
		OnCheckpoint: func(_ context.Context, history []llm.Message) error {
			checkpoints = append(checkpoints, history)
			return nil
		},
		OnTurn: func(history []llm.Message, _ StopCause, _ UsageTotals) {
			finalHistory = history
		},
	}, DefaultBudget(), "store this")

	require.Contains(t, string(executed), secret, "the tool did not receive the real credential")
	for _, event := range events {
		require.NotContains(t, string(event.Input), secret, "an event exposed a tool credential")
	}
	for _, request := range prov.seen[1:] {
		for _, message := range request.Messages {
			if len(message.ToolCalls) > 0 {
				require.Equal(t, opaque, message.Opaque, "required provider replay data was not preserved in memory")
			}
			for _, call := range message.ToolCalls {
				require.NotContains(t, string(call.Input), secret, "a later provider request exposed a tool credential")
			}
		}
	}
	for _, checkpoint := range checkpoints {
		encoded, err := json.Marshal(checkpoint)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), secret, "a checkpoint exposed a tool credential")
	}
	encoded, err := json.Marshal(finalHistory)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), secret, "final persisted history exposed a tool credential")
}

func TestToolInputRedactionFailsClosed(t *testing.T) {
	for name, redact := range map[string]func(string, json.RawMessage) json.RawMessage{
		"invalid JSON": func(string, json.RawMessage) json.RawMessage { return json.RawMessage(`not-json`) },
		"panic":        func(string, json.RawMessage) json.RawMessage { panic("broken redactor") },
	} {
		t.Run(name, func(t *testing.T) {
			session := &Session{setup: Setup{RedactToolInput: redact}}
			visible := session.visibleToolInput(llm.ToolCall{Name: "write", Input: json.RawMessage(`{"secret":"value"}`)})
			require.JSONEq(t, `{"redacted":true}`, string(visible))
		})
	}
}

func TestVisibleMessagePreservesOpaquePayloadWhenToolInputIsSemanticallyUnchanged(t *testing.T) {
	opaque := map[string]any{"thinking": "signed-provider-block"}
	input := json.RawMessage(`{ "z": 1, "a": 2 }`)
	session := &Session{setup: Setup{RedactToolInput: func(_ string, value json.RawMessage) json.RawMessage {
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(value, &decoded))
		rematerialized, err := json.Marshal(decoded)
		require.NoError(t, err)
		return rematerialized
	}}}

	visible := session.visibleMessage(llm.Message{
		Role:      llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{{Name: "list_buckets", Input: input}},
		Opaque:    opaque,
	})

	require.Equal(t, opaque, visible.Opaque)
	require.JSONEq(t, string(input), string(visible.ToolCalls[0].Input))
}

// A denied call must be visible to the user as a denial, not buried as a
// generic tool error — the agent asked for something it may not do.
func TestSessionSurfacesRefusalAsItsOwnEvent(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("call-1", "writer", `{}`),
		textTurn("I could not do that"),
	}}
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader, writer), Grant: Advisor,
	}, DefaultBudget(), "change something")

	var refusal Event
	for _, ev := range events {
		if ev.Type == EventRefused {
			refusal = ev
		}
	}
	if refusal.Type != EventRefused {
		t.Fatalf("expected a refused event, got %v", types(events))
	}
	// The host needs the exact missing access to offer a precise approval.
	if refusal.Needs != "routing:change" {
		t.Errorf("refusal event should carry the missing scope, got %q", refusal.Needs)
	}
}

// A refusal must be recoverable within the same session: the host approves,
// widens the grant, and the next turn sees the tool.
func TestWidenMakesARefusedToolAvailable(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("call-1", "writer", `{}`),
		textTurn("blocked"),
		toolTurn("call-2", "writer", `{}`),
		textTurn("done"),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := NewSession(ctx, Setup{
		Provider: prov, Kit: mustKit(t, reader, writer), Grant: Advisor,
		Prompt: "test", Logger: quietLogger(),
	}, DefaultBudget())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	drainTurn := func() []Event {
		var events []Event
		for ev := range sess.Events() {
			events = append(events, ev)
			if ev.Type == EventDone {
				return events
			}
		}
		return events
	}

	if err := sess.Send("change something"); err != nil {
		t.Fatal(err)
	}
	if first := drainTurn(); !hasType(first, EventRefused) {
		t.Fatal("first turn should have been refused")
	}

	if err := sess.Widen(Need(DomainRouting, Change)); err != nil {
		t.Fatal(err)
	}

	if err := sess.Send("try again"); err != nil {
		t.Fatal(err)
	}
	second := drainTurn()
	if hasType(second, EventRefused) {
		t.Fatal("the widened grant was not applied")
	}
	if !hasType(second, EventToolResult) {
		t.Fatalf("expected the tool to run, got %v", types(second))
	}

	// The model must also be shown the tool it can now use.
	lastRequest := prov.seen[len(prov.seen)-1]
	if !advertises(lastRequest, "writer") {
		t.Error("the newly permitted tool was not advertised after widening")
	}
}

func advertises(req llm.Request, name string) bool {
	for _, def := range req.Tools {
		if def.Name == name {
			return true
		}
	}
	return false
}

// Running out of steps must end the turn honestly rather than silently.
func TestSessionStopsAtIterationBudget(t *testing.T) {
	turns := make([]*llm.Response, 0, 10)
	for i := 0; i < 10; i++ {
		turns = append(turns, toolTurn("call", "reader", `{}`))
	}
	prov := &fakeProvider{turns: turns}

	budget := DefaultBudget()
	budget.MaxIterations = 3
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
	}, budget, "loop forever")

	done := lastEvent(events)
	if done.Reason != StopCauseMaxIter {
		t.Fatalf("expected the iteration budget to stop the turn, got %q", done.Reason)
	}
	if prov.calls > budget.MaxIterations {
		t.Errorf("loop ran %d inferences past a budget of %d", prov.calls, budget.MaxIterations)
	}
	if !hasTextContaining(events, "step limit") {
		t.Error("the user was not told the turn was cut short")
	}
}

func TestSessionStopsAtTokenBudget(t *testing.T) {
	turns := make([]*llm.Response, 0, 10)
	for i := 0; i < 10; i++ {
		turns = append(turns, toolTurn("call", "reader", `{}`))
	}
	prov := &fakeProvider{turns: turns}

	budget := DefaultBudget()
	budget.MaxTokens = 20 // two turns of the fake's 15-token spend
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
	}, budget, "spend it all")

	if lastEvent(events).Reason != StopCauseTokenBudget {
		t.Fatalf("expected the token budget to stop the turn, got %q", lastEvent(events).Reason)
	}
}

// A turn that rereads a large cached context on every round trip must not be
// charged full price for each reread: the budget meters effective tokens,
// with cache reads discounted 10x. Counting raw tokens here (~545k) would cut
// the turn off after two iterations; the effective spend (~75k) fits.
func TestTokenBudgetDiscountsCacheReads(t *testing.T) {
	cached := llm.Usage{InputTokens: 60_000, CacheRead: 58_000, OutputTokens: 500}
	turns := make([]*llm.Response, 0, 9)
	for i := 0; i < 8; i++ {
		turn := toolTurn("call", "reader", `{}`)
		turn.Usage = cached
		turns = append(turns, turn)
	}
	done := textTurn("done")
	done.Usage = cached
	turns = append(turns, done)
	prov := &fakeProvider{turns: turns}

	budget := DefaultBudget()
	budget.MaxTokens = 100_000
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
	}, budget, "reread the world")

	if lastEvent(events).Reason == StopCauseTokenBudget {
		t.Fatal("cache-read-heavy turn was cut off by the token budget")
	}
	if prov.calls != 9 {
		t.Errorf("expected all 9 scripted turns to run, got %d", prov.calls)
	}
}

// A turn cut off at the output limit may carry a half-written tool call.
// Executing it would act on arguments the model never finished choosing.
func TestTruncatedTurnDoesNotExecuteItsToolCalls(t *testing.T) {
	var ran bool
	watched := Tool{
		Name: "reader", Purpose: "reads", Params: NoParams(),
		Needs: Need(DomainRouting, See),
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			ran = true
			return Say("ran"), nil
		},
	}
	truncated := toolTurn("call-1", "reader", `{"ref":"acme-pro`)
	truncated.StopReason = llm.StopMaxTokens

	prov := &fakeProvider{turns: []*llm.Response{truncated, textTurn("recovered")}}
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, watched), Grant: Advisor,
	}, DefaultBudget(), "do a big thing")

	if ran {
		t.Fatal("a tool call from a truncated turn was executed")
	}
	if lastEvent(events).Reason != StopCauseComplete {
		t.Fatalf("the loop should recover from truncation, got %q", lastEvent(events).Reason)
	}
	// The model must be told why, so it can retry smaller.
	if len(prov.seen) < 2 {
		t.Fatal("expected a follow-up inference after truncation")
	}
	last := prov.seen[1].Messages[len(prov.seen[1].Messages)-1]
	if len(last.ToolResults) != 1 || !last.ToolResults[0].IsError {
		t.Fatalf("truncated call was not failed back to the model: %+v", last)
	}
}

func TestSessionReportsProviderFailure(t *testing.T) {
	prov := &fakeProvider{err: context.DeadlineExceeded}
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
	}, DefaultBudget(), "hi")

	if lastEvent(events).Reason == StopCauseComplete {
		t.Fatal("a provider failure must not report a complete turn")
	}
}

// Only tools the session's policy grants may be advertised to the model.
func TestSessionAdvertisesOnlyPermittedTools(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("ok")}}
	runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader, writer), Grant: Advisor,
	}, DefaultBudget(), "hi")

	if len(prov.seen) == 0 {
		t.Fatal("no inference call recorded")
	}
	if advertises(prov.seen[0], "writer") {
		t.Fatal("a tool the grant forbids was advertised to the model")
	}
}

func TestNewSessionRequiresCollaborators(t *testing.T) {
	ctx := context.Background()
	if _, err := NewSession(ctx, Setup{Kit: mustKit(t), Prompt: "x"}, Budget{}); !errors.Is(err, ErrNoProvider) {
		t.Errorf("expected ErrNoProvider, got %v", err)
	}
	if _, err := NewSession(ctx, Setup{Provider: &fakeProvider{}, Prompt: "x"}, Budget{}); !errors.Is(err, ErrNoKit) {
		t.Errorf("expected ErrNoKit, got %v", err)
	}
	if _, err := NewSession(ctx, Setup{Provider: &fakeProvider{}, Kit: mustKit(t)}, Budget{}); !errors.Is(err, ErrNoPrompt) {
		t.Errorf("expected ErrNoPrompt, got %v", err)
	}
}

func hasType(events []Event, typ EventType) bool {
	for _, ev := range events {
		if ev.Type == typ {
			return true
		}
	}
	return false
}

func hasText(events []Event, want string) bool {
	for _, ev := range events {
		if ev.Type == EventText && ev.Text == want {
			return true
		}
	}
	return false
}

func hasTextContaining(events []Event, want string) bool {
	for _, ev := range events {
		if ev.Type == EventText && strings.Contains(ev.Text, want) {
			return true
		}
	}
	return false
}

func types(events []Event) []EventType {
	out := make([]EventType, 0, len(events))
	for _, ev := range events {
		out = append(out, ev.Type)
	}
	return out
}

// A resumed session must show the model the seeded history: that is the whole
// point of a session store, and losing it silently would look like amnesia.
func TestSeededHistoryReachesTheProvider(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("welcome back")}}
	prior := []llm.Message{
		{Role: llm.RoleUser, Text: "earlier question"},
		{Role: llm.RoleAssistant, Text: "earlier answer"},
	}
	runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor, History: prior,
	}, DefaultBudget(), "and now?")

	req := prov.seen[0]
	if len(req.Messages) != 3 {
		t.Fatalf("expected seeded history plus the new message, got %d messages", len(req.Messages))
	}
	if req.Messages[0].Text != "earlier question" || req.Messages[1].Text != "earlier answer" {
		t.Fatalf("seeded history was reordered or lost: %+v", req.Messages)
	}
}

func TestSeededHistoryIsRedactedBeforeProviderAndCheckpoint(t *testing.T) {
	const secret = "legacy-alert-secret"
	prior := []llm.Message{
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
			ID: "call-legacy", Name: "create_alert_policy",
			Input: json.RawMessage(`{"destination":{"token":"` + secret + `"}}`),
		}}, Opaque: map[string]any{"provider_tool_input": secret}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{CallID: "call-legacy", Content: "created"}}},
	}
	prov := &fakeProvider{turns: []*llm.Response{textTurn("welcome back")}}
	var checkpoint []llm.Message
	runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor, History: prior,
		RedactToolInput: func(_ string, _ json.RawMessage) json.RawMessage {
			return json.RawMessage(`{"destination":{"token":"[REDACTED]"}}`)
		},
		OnCheckpoint: func(_ context.Context, history []llm.Message) error {
			checkpoint = history
			return nil
		},
	}, DefaultBudget(), "and now?")

	providerHistory, err := json.Marshal(prov.seen[0].Messages)
	require.NoError(t, err)
	require.NotContains(t, string(providerHistory), secret)
	require.Contains(t, string(providerHistory), "[REDACTED]")
	require.Nil(t, prov.seen[0].Messages[0].Opaque)

	persisted, err := json.Marshal(checkpoint)
	require.NoError(t, err)
	require.NotContains(t, string(persisted), secret)
	require.Contains(t, string(persisted), "[REDACTED]")

	original, err := json.Marshal(prior)
	require.NoError(t, err)
	require.Contains(t, string(original), secret, "the caller's seed was mutated")
}

func TestPromptCacheKeyGroupsIdenticalStablePrefixesAcrossSessions(t *testing.T) {
	request := func(sessionID, prompt string) llm.Request {
		provider := &fakeProvider{turns: []*llm.Response{textTurn("done")}}
		runTurn(t, Setup{
			Provider: provider, Kit: mustKit(t, reader), Grant: Advisor,
			SessionID: sessionID, Prompt: prompt,
		}, DefaultBudget(), "tenant-specific request")
		require.Len(t, provider.seen, 1)
		return provider.seen[0]
	}

	first := request("conversation-a", "stable prompt")
	second := request("conversation-b", "stable prompt")
	changed := request("conversation-c", "changed prompt")
	require.NotEmpty(t, first.CacheKey)
	require.Equal(t, first.CacheKey, second.CacheKey,
		"conversation IDs fragmented an otherwise reusable prompt prefix")
	require.NotEqual(t, first.CacheKey, changed.CacheKey,
		"different prompt prefixes were routed to the same cache group")
}

// OnTurn is the persistence seam: it must see the complete history including
// this turn's exchange, and the honest stop cause.
func TestOnTurnReceivesTheFullHistory(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("call-1", "reader", `{}`),
		textTurn("all done"),
	}}
	var gotHistory []llm.Message
	var gotCause StopCause
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
		OnTurn: func(history []llm.Message, cause StopCause, totals UsageTotals) {
			gotHistory, gotCause = history, cause
		},
	}, DefaultBudget(), "look it up")

	if lastEvent(events).Reason != StopCauseComplete {
		t.Fatalf("turn did not complete: %+v", lastEvent(events))
	}
	if gotCause != StopCauseComplete {
		t.Fatalf("OnTurn saw cause %q", gotCause)
	}
	// user + assistant(tool call) + user(tool result) + assistant(text)
	if len(gotHistory) != 4 {
		t.Fatalf("OnTurn got a partial history: %d messages", len(gotHistory))
	}
	if gotHistory[3].Text != "all done" {
		t.Fatalf("the final assistant message is missing: %+v", gotHistory[3])
	}
}

func TestInferenceTelemetryReachesTheHostAndTurnTotals(t *testing.T) {
	var traces []InferenceTrace
	var totals UsageTotals
	events := runTurn(t, Setup{
		Provider: &timedStreamer{}, Kit: mustKit(t), Grant: Advisor,
		OnInference: func(trace InferenceTrace) { traces = append(traces, trace) },
		OnTurn:      func(_ []llm.Message, _ StopCause, got UsageTotals) { totals = got },
	}, DefaultBudget(), "answer")

	if len(traces) != 1 {
		t.Fatalf("expected one provider trace, got %d", len(traces))
	}
	trace := traces[0]
	if trace.Provider != "timed-streamer" || trace.Attempt != 1 || trace.Failed {
		t.Fatalf("provider trace lost identity or outcome: %+v", trace)
	}
	if !trace.HasTTFT || trace.Latency < trace.TTFT || trace.Usage.OutputTokens != 20 {
		t.Fatalf("provider trace lost timing or usage: %+v", trace)
	}
	if totals.ModelCalls != 1 || totals.TTFTSamples != 1 || totals.TimedOutputTokens != 20 {
		t.Fatalf("turn totals lost provider telemetry: %+v", totals)
	}
	if got := lastEvent(events).Usage; got == nil || got.ModelCalls != 1 {
		t.Fatalf("done event lost provider telemetry: %+v", got)
	}
}

func TestInferenceCorrelationAndCacheMissAttribution(t *testing.T) {
	first := toolTurn("call-1", "reader", `{}`)
	first.Usage = llm.Usage{InputTokens: 5_000, OutputTokens: 20}
	second := textTurn("done")
	second.Usage = llm.Usage{InputTokens: 5_200, OutputTokens: 20, CacheRead: 1_000}
	prov := &fakeProvider{
		turns: []*llm.Response{first, second},
		info: llm.ModelInfo{Pricing: &llm.Pricing{
			InputPerMillion: 3, CacheReadPerMillion: 0.3,
		}},
	}
	var traces []InferenceTrace
	var toolTrace Trace
	kit := mustKit(t, reader).Guarded(Record(func(_ context.Context, trace Trace) { toolTrace = trace }))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sess, err := NewSession(ctx, Setup{
		SessionID: "correlation", Provider: prov, Kit: kit, Grant: Advisor,
		Prompt: "test", Logger: quietLogger(),
		OnInference: func(trace InferenceTrace) { traces = append(traces, trace) },
	}, DefaultBudget())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	receipt, err := sess.Submit(Prompt{ID: "request-42", Text: "look it up"})
	if err != nil || !receipt.New {
		t.Fatalf("submit: %+v, %v", receipt, err)
	}
	var done Event
	for ev := range sess.Events() {
		if ev.Type == EventDone {
			done = ev
			break
		}
	}

	if len(traces) != 2 {
		t.Fatalf("expected two traces, got %d", len(traces))
	}
	if traces[0].TurnID != "request-42" || traces[1].TurnID != "request-42" {
		t.Fatalf("provider attempts lost turn correlation: %+v", traces)
	}
	if traces[0].RequestID == "" || traces[0].RequestID == traces[1].RequestID {
		t.Fatalf("logical provider requests are not distinct: %+v", traces)
	}
	if toolTrace.TurnID != "request-42" || toolTrace.CallID != "call-1" || toolTrace.Iteration != 1 || toolTrace.RequestID != traces[0].RequestID {
		t.Fatalf("tool trace lost correlation: %+v", toolTrace)
	}
	miss := traces[1]
	if miss.PrefixHash == "" || miss.ExpectedCacheTokens != 5_000 || miss.CacheMissTokens != 4_000 || miss.CacheMissReason != "cache_miss" {
		t.Fatalf("cache miss was not attributed: %+v", miss)
	}
	if miss.CacheMissCostUSD <= 0 || done.Usage.CacheMissTokens != 4_000 {
		t.Fatalf("cache miss cost/totals were not accumulated: trace=%+v totals=%+v", miss, done.Usage)
	}
}

func TestProviderModelInfoSuppliesCompactionWindow(t *testing.T) {
	prov := &fakeProvider{info: llm.ModelInfo{ContextTokens: 123_456, MaxOutputTokens: 8_000}}
	sess, err := NewSession(t.Context(), Setup{
		Provider: prov, Kit: mustKit(t), Prompt: "test", Logger: quietLogger(),
	}, DefaultBudget())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if sess.setup.Compact == nil || sess.setup.Compact.ContextTokens != 123_456 {
		t.Fatalf("provider context window did not configure compaction: %+v", sess.setup.Compact)
	}
	if sess.budget.MaxOutputTokens != 8_000 {
		t.Fatalf("provider output limit did not cap the session budget: %+v", sess.budget)
	}
}

func TestUsageTotalsDeriveLatencyAndThroughput(t *testing.T) {
	u := UsageTotals{
		ModelCalls: 2, ModelLatencyMs: 3000,
		TTFTSamples: 2, TTFTTotalMs: 400,
		GenerationMs: 2000, TimedOutputTokens: 100,
	}
	if u.AverageModelLatency() != 1500*time.Millisecond {
		t.Fatalf("wrong average model latency: %s", u.AverageModelLatency())
	}
	if ttft, ok := u.AverageTTFT(); !ok || ttft != 200*time.Millisecond {
		t.Fatalf("wrong average TTFT: %s, %v", ttft, ok)
	}
	if u.OutputTokensPerSecond() != 50 {
		t.Fatalf("wrong output throughput: %.1f", u.OutputTokensPerSecond())
	}
}

// Checkpoint failure is a safety stop: the assistant turn naming the mutation
// must be durable before the mutation is allowed to run.
func TestCheckpointFailureStopsBeforeToolExecution(t *testing.T) {
	var ran bool
	mutator := Tool{
		Name: "mutator", Purpose: "Changes something in the test account.", Params: NoParams(),
		Needs: Need(DomainRouting, Change),
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			ran = true
			return Say("changed"), nil
		},
	}
	checkpoints := 0
	events := runTurn(t, Setup{
		Provider: &fakeProvider{turns: []*llm.Response{toolTurn("c1", "mutator", `{}`)}},
		Kit:      mustKit(t, mutator), Grant: Assistant,
		OnCheckpoint: func(context.Context, []llm.Message) error {
			checkpoints++
			if checkpoints == 2 { // user prompt saved; assistant tool intent fails
				return errors.New("database unavailable")
			}
			return nil
		},
	}, DefaultBudget(), "change it")

	if ran {
		t.Fatal("a live mutation ran after its intent failed to persist")
	}
	if lastEvent(events).Reason != StopCauseStoreFail {
		t.Fatalf("checkpoint failure reported %q", lastEvent(events).Reason)
	}
}

type firstTurnThenTextProvider struct {
	mu       sync.Mutex
	requests []llm.Request
	first    *llm.Response
}

func (p *firstTurnThenTextProvider) Name() string { return "interruptible" }
func (p *firstTurnThenTextProvider) Infer(_ context.Context, req llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.first != nil {
		resp := p.first
		p.first = nil
		return resp, nil
	}
	return textTurn("followed the new instruction"), nil
}

// Steering cancels the in-flight call, preserves earlier results, answers
// every unrun call, and starts the human's replacement instruction next.
func TestSteerCancelsAndContinuesFromCompletedWork(t *testing.T) {
	slowStarted := make(chan struct{})
	quickRuns := 0
	quick := Tool{
		Name: "quick", Purpose: "Completes one useful read immediately.", Params: NoParams(),
		Needs: Need(DomainRouting, See),
		Invoke: func(context.Context, json.RawMessage) (Output, error) {
			quickRuns++
			return Say("quick result"), nil
		},
	}
	slow := Tool{
		Name: "slow", Purpose: "Waits until the user interrupts the call.", Params: NoParams(),
		Needs: Need(DomainRouting, See),
		Invoke: func(ctx context.Context, _ json.RawMessage) (Output, error) {
			close(slowStarted)
			<-ctx.Done()
			return Output{}, ctx.Err()
		},
	}
	prov := &firstTurnThenTextProvider{first: &llm.Response{
		Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "quick-1", Name: "quick", Input: json.RawMessage(`{}`)},
			{ID: "slow-1", Name: "slow", Input: json.RawMessage(`{}`)},
		}},
		StopReason: llm.StopToolUse,
	}}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sess, err := NewSession(ctx, Setup{
		Provider: prov, Kit: mustKit(t, quick, slow), Grant: Advisor,
		Prompt: "test", Logger: quietLogger(),
	}, DefaultBudget())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.Send("do the old plan"); err != nil {
		t.Fatal(err)
	}
	<-slowStarted
	if err := sess.Steer("stop there and use what is already done"); err != nil {
		t.Fatal(err)
	}

	var done []Event
	for ev := range sess.Events() {
		if ev.Type == EventDone {
			done = append(done, ev)
			if len(done) == 2 {
				break
			}
		}
	}
	if done[0].Reason != StopCauseCanceled || done[1].Reason != StopCauseComplete {
		t.Fatalf("steered turn causes: %+v", done)
	}
	if quickRuns != 1 {
		t.Fatalf("completed work ran %d times", quickRuns)
	}

	prov.mu.Lock()
	reqs := append([]llm.Request(nil), prov.requests...)
	prov.mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("expected the original and steered inference, got %d", len(reqs))
	}
	last := reqs[1].Messages
	if last[len(last)-1].Text != "stop there and use what is already done" {
		t.Fatalf("steering instruction was not queued: %+v", last)
	}
	var sawQuick bool
	for _, m := range last {
		for _, result := range m.ToolResults {
			if result.CallID == "quick-1" && result.Content == "quick result" {
				sawQuick = true
			}
		}
	}
	if !sawQuick {
		t.Fatal("the steered turn lost completed tool work")
	}
}

// streamingProvider fakes an llm.Streamer: deltas first, then the response.
type streamingProvider struct{ fakeProvider }

func (p *streamingProvider) InferStream(ctx context.Context, req llm.Request, onDelta func(string)) (*llm.Response, error) {
	resp, err := p.Infer(ctx, req)
	if err == nil && resp.Message.Text != "" {
		mid := len(resp.Message.Text) / 2
		onDelta(resp.Message.Text[:mid])
		onDelta(resp.Message.Text[mid:])
	}
	return resp, err
}

// Streaming is presentation, not behaviour: deltas concatenate to the final
// text, and the complete EventText still arrives so non-streaming hosts see
// nothing different.
func TestStreamingDeltasPrecedeTheFullText(t *testing.T) {
	prov := &streamingProvider{fakeProvider{turns: []*llm.Response{textTurn("streamed hello")}}}
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
	}, DefaultBudget(), "hi")

	var deltas []string
	var sawFull bool
	for _, ev := range events {
		switch ev.Type {
		case EventTextDelta:
			if sawFull {
				t.Fatal("a delta arrived after the full text")
			}
			deltas = append(deltas, ev.Text)
		case EventText:
			sawFull = true
		}
	}
	if got := strings.Join(deltas, ""); got != "streamed hello" {
		t.Fatalf("deltas do not concatenate to the text: %q", got)
	}
	if !sawFull {
		t.Fatal("the complete EventText was dropped; non-streaming hosts would go blind")
	}
}

func TestSendWithCarriesAttachmentsIntoTheRequestAndHistory(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("that is a 502 from your origin")}}
	sess, err := NewSession(t.Context(), Setup{
		Provider: prov, Kit: mustKit(t), Grant: Advisor,
		Prompt: "you are a test agent", Logger: quietLogger(),
	}, Budget{MaxIterations: 2, TurnTimeout: 5 * time.Second})
	require.NoError(t, err)
	defer sess.Close()

	shot := llm.Attachment{MediaType: "image/png", Data: []byte{0x89, 0x50}, Name: "shot.png"}
	require.NoError(t, sess.SendWith("what failed here?", shot))
	for ev := range sess.Events() {
		if ev.Type == EventDone {
			break
		}
	}

	prov.mu.Lock()
	defer prov.mu.Unlock()
	require.Len(t, prov.seen, 1)
	sent := prov.seen[0].Messages[0]
	require.Equal(t, llm.RoleUser, sent.Role)
	require.Equal(t, "what failed here?", sent.Text)
	require.Equal(t, []llm.Attachment{shot}, sent.Attachments)
}

func TestAnUnsendableAttachmentIsNeverAdmitted(t *testing.T) {
	prov := &fakeProvider{}
	sess, err := NewSession(t.Context(), Setup{
		Provider: prov, Kit: mustKit(t), Grant: Advisor,
		Prompt: "you are a test agent", Logger: quietLogger(),
	}, Budget{MaxIterations: 2, TurnTimeout: 5 * time.Second})
	require.NoError(t, err)
	defer sess.Close()

	// Rejected at the door: a durably admitted prompt that cannot be sent would
	// be replayed into the same failure on every recovery.
	err = sess.SendWith("look at this", llm.Attachment{MediaType: "text/csv", Data: []byte("a,b")})
	require.ErrorContains(t, err, "text/csv")

	_, err = sess.Submit(Prompt{
		ID: "p1", Text: "and this",
		Attachments: []llm.Attachment{{MediaType: "image/png"}},
	})
	require.ErrorContains(t, err, "is empty")
}

// A tool the grant refuses but an approval could unlock must be offered to
// the model: it cannot ask for something it has never been shown.
func TestAskableToolsAreOfferedToTheModel(t *testing.T) {
	k := mustKit(t, writer, eraser)
	prov := &fakeProvider{}
	runTurn(t, Setup{Provider: prov, Kit: k, Grant: Assistant, Askable: Custodian, Prompt: "p", Logger: quietLogger()}, DefaultBudget(), "hi")
	if !advertises(prov.seen[0], "eraser") {
		t.Fatal("askable deleting tool was not offered to the model")
	}

	// Without Askable it stays hidden.
	prov2 := &fakeProvider{}
	runTurn(t, Setup{Provider: prov2, Kit: k, Grant: Assistant, Prompt: "p", Logger: quietLogger()}, DefaultBudget(), "hi")
	if advertises(prov2.seen[0], "eraser") {
		t.Fatal("a tool the grant refuses must not be offered without an askable grant")
	}
}
