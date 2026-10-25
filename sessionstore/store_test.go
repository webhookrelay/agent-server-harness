package sessionstore_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/sessionreview"
	"github.com/webhookrelay/agent-server-harness/sessionstore"
)

// The tests run over in-memory sqlite: gorm is the seam, so anything it can
// automigrate exercises the same code paths postgres will.
func newStore(t *testing.T) *sessionstore.Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Discard,
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	store, err := sessionstore.New(db)
	require.NoError(t, err)
	return store
}

func mustEmptyKit(t *testing.T) *harness.Kit {
	t.Helper()
	kit, err := harness.NewKit()
	require.NoError(t, err)
	return kit
}

func history() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Text: "list my buckets"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "relay_buckets", Input: json.RawMessage(`{}`)},
		}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{
			{CallID: "c1", Content: "2 buckets"},
		}},
		{Role: llm.RoleAssistant, Text: "You have two buckets."},
	}
}

func TestHistorySurvivesTheRoundTrip(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()

	require.NoError(t, store.SaveTurn(ctx, "s1", history(), harness.StopCauseComplete,
		harness.UsageTotals{InputTokens: 100, OutputTokens: 20, ToolCalls: 1}))

	got, found, err := store.History(ctx, "s1")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, history(), got,
		"a resumed session would see a different conversation than the one that happened")

	_, found, err = store.History(ctx, "nope")
	require.NoError(t, err)
	require.False(t, found, "a missing session must be distinguishable from an empty one")
}

func TestTotalsAccumulateAcrossTurns(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()

	h := history()
	require.NoError(t, store.SaveTurn(ctx, "s1", h[:2], harness.StopCauseComplete,
		harness.UsageTotals{InputTokens: 100, OutputTokens: 10, CacheRead: 80, ToolCalls: 1, Iterations: 2,
			ModelCalls: 1, ModelLatencyMs: 1200, TTFTSamples: 1, TTFTTotalMs: 200,
			GenerationMs: 1000, TimedOutputTokens: 10}))
	require.NoError(t, store.SaveTurn(ctx, "s1", h, harness.StopCauseMaxIter,
		harness.UsageTotals{InputTokens: 200, OutputTokens: 30, CacheRead: 150, ToolCalls: 2, Iterations: 3,
			ModelCalls: 2, ModelFailures: 1, ModelLatencyMs: 2800, TTFTSamples: 1,
			TTFTTotalMs: 300, GenerationMs: 2000, TimedOutputTokens: 30}))

	sessions, err := store.Sessions(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	rec := sessions[0]
	require.Equal(t, 2, rec.Turns)
	require.Equal(t, "max_iterations", rec.LastStopCause,
		"the header must carry the honest last stop cause")
	require.Equal(t, 300, rec.InputTokens)
	require.Equal(t, 230, rec.CacheReadTokens)
	require.Equal(t, 3, rec.ToolCalls)
	require.Equal(t, 5, rec.Iterations)
	require.Equal(t, 3, rec.ModelCalls)
	require.Equal(t, 1, rec.ModelFailures)
	require.EqualValues(t, 4000, rec.ModelLatencyMs)
	require.Equal(t, 2, rec.TTFTSamples)
	require.EqualValues(t, 500, rec.TTFTTotalMs)
	require.EqualValues(t, 3000, rec.GenerationMs)
	require.Equal(t, 40, rec.TimedOutputTokens)

	// The stored history is the latest, not an append of both saves.
	got, _, err := store.History(ctx, "s1")
	require.NoError(t, err)
	require.Len(t, got, 4)
}

func TestCheckpointPersistsProgressWithoutCompletingATurn(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()
	partial := history()[:3]

	record := store.Checkpoint("active")
	require.NoError(t, record(ctx, partial))

	got, found, err := store.History(ctx, "active")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, partial, got, "a restart lost the latest completed tool result")

	sessions, err := store.Sessions(ctx, 10, 0)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.Zero(t, sessions[0].Turns, "an in-progress checkpoint counted as a completed turn")
}

func TestGuardRecordsToolCallsIncludingRefusals(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()

	kit, err := harness.NewKit([]harness.Tool{{
		Name: "reader", Purpose: "Read.", Params: harness.NoParams(),
		Needs: harness.Need(harness.DomainDocs, harness.See),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			return harness.Say("data"), nil
		},
	}})
	require.NoError(t, err)
	kit = kit.Guarded(store.Guard("s1"))

	allowed := harness.NewGrant("r", harness.Need(harness.DomainDocs, harness.See))
	kit.Run(ctx, harness.Call{Tool: "reader", Args: json.RawMessage(`{}`), Grant: allowed,
		TurnID: "turn-1", RequestID: "request-1", CallID: "call-1", Iteration: 2})
	kit.Run(ctx, harness.Call{Tool: "reader", Args: json.RawMessage(`{}`), Grant: harness.NewGrant("none")})

	calls, err := store.ToolCalls(ctx, "s1", 10)
	require.NoError(t, err)
	require.Len(t, calls, 2)
	require.False(t, calls[0].Refused)
	require.Equal(t, "turn-1", calls[0].TurnID)
	require.Equal(t, "call-1", calls[0].CallID)
	require.Equal(t, "request-1", calls[0].RequestID)
	require.Equal(t, 2, calls[0].Iteration)
	require.True(t, calls[1].Refused, "the refusal row is the one an operator most wants")
	require.Equal(t, "docs:see", calls[1].Missing)
	recent, err := store.ToolCalls(ctx, "s1", 1)
	require.NoError(t, err)
	require.Len(t, recent, 1)
	require.True(t, recent[0].Refused, "a limited review loaded the oldest call instead of the latest")
}

// The whole loop: run a session with the store hooked in, then resume it and
// check the model sees the first conversation. This is the integration a
// host copies.
func TestASessionResumesFromTheStore(t *testing.T) {
	store := newStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	kit, err := harness.NewKit([]harness.Tool{})
	require.NoError(t, err)
	grant := harness.NewGrant("chat")

	run := func(prov llm.Provider, historySeed []llm.Message, msg string) {
		session, err := harness.NewSession(ctx, harness.Setup{
			Provider: prov, Kit: kit, Grant: grant, Prompt: "test agent",
			History:      historySeed,
			OnCheckpoint: store.Checkpoint("conv-1"),
			OnTurn:       store.Hook("conv-1"),
		}, harness.Budget{TurnTimeout: 10 * time.Second})
		require.NoError(t, err)
		defer session.Close()
		require.NoError(t, session.Send(msg))
		for ev := range session.Events() {
			if ev.Type == harness.EventDone {
				return
			}
		}
	}

	run(harnesstest.Script(harnesstest.Text("the answer is 4")), nil, "what is 2+2?")

	seed, found, err := store.History(ctx, "conv-1")
	require.NoError(t, err)
	require.True(t, found)

	second := harnesstest.Script(harnesstest.Text("as I said, 4"))
	run(second, seed, "what did you say earlier?")

	req := second.Requests()[0]
	require.Len(t, req.Messages, 3, "the resumed session lost the first exchange")
	require.Equal(t, "what is 2+2?", req.Messages[0].Text)
	require.Equal(t, "the answer is 4", req.Messages[1].Text)

	final, _, err := store.History(ctx, "conv-1")
	require.NoError(t, err)
	require.Len(t, final, 4, "the store did not keep both turns")
}

func TestDeleteRemovesEverything(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()

	require.NoError(t, store.SaveTurn(ctx, "s1", history(), harness.StopCauseComplete, harness.UsageTotals{}))
	require.NoError(t, store.Describe(ctx, "s1", "openai-compat/qwen", "assistant"))
	_, err := store.SaveReview(ctx, "s1", sessionreview.Report{SessionID: "s1", Findings: []sessionreview.Finding{{
		Code: "delete-me", Category: "test", Severity: sessionreview.SeverityInfo,
		Title: "temporary", Improvement: "none",
	}}})
	require.NoError(t, err)
	_, err = store.Admissions("s1").Admit(ctx, harness.Prompt{ID: "p1", Text: "temporary"})
	require.NoError(t, err)
	recorder := store.Recorder("s1")
	recorder.Inference(harness.InferenceTrace{Provider: "model", Latency: time.Second})
	recorder.Hook()(history(), harness.StopCauseComplete, harness.UsageTotals{ModelCalls: 1, ModelLatencyMs: 1000})
	require.NoError(t, store.Delete(ctx, "s1"))

	_, found, err := store.History(ctx, "s1")
	require.NoError(t, err)
	require.False(t, found)
	reviews, err := store.Reviews(ctx, "s1", 10)
	require.NoError(t, err)
	require.Empty(t, reviews, "deleting a session left its transcript reviews behind")
	inferences, err := store.Inferences(ctx, "s1", 10)
	require.NoError(t, err)
	require.Empty(t, inferences, "deleting a session left its inference telemetry behind")
	prompts, err := store.Prompts(ctx, "s1", 10)
	require.NoError(t, err)
	require.Empty(t, prompts, "deleting a session left durable prompt admissions behind")
	findings, err := store.Findings(ctx, []string{"s1"}, sessionstore.FindingQuery{})
	require.NoError(t, err)
	require.Empty(t, findings, "deleting a session left normalized findings behind")
}

func TestDescribeDoesNotClobberTotals(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()

	require.NoError(t, store.SaveTurn(ctx, "s1", history(), harness.StopCauseComplete,
		harness.UsageTotals{InputTokens: 100}))
	require.NoError(t, store.Describe(ctx, "s1", "openai-compat/qwen", "assistant"))

	sessions, err := store.Sessions(ctx, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 100, sessions[0].InputTokens, "Describe wiped the accumulated totals")
	require.Equal(t, "openai-compat/qwen", sessions[0].Provider)
}

// A history that ends on unanswered tool calls — written by other tooling or
// snapshotted mid-crash — must load with every call answered, because a
// provider rejects a dangling tool call outright.
func TestDanglingToolCallsAreRepairedOnLoad(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()

	dangling := []llm.Message{
		{Role: llm.RoleUser, Text: "do two things"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "a", Name: "one", Input: json.RawMessage(`{}`)},
			{ID: "b", Name: "two", Input: json.RawMessage(`{}`)},
		}},
		// Only call "a" ever got a result.
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{CallID: "a", Content: "done"}}},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "c", Name: "three", Input: json.RawMessage(`{}`)},
		}},
		// Call "c" has no result at all: the session died here.
	}
	require.NoError(t, store.SaveTurn(ctx, "crashed", dangling, harness.StopCauseProviderFail, harness.UsageTotals{}))

	got, found, err := store.History(ctx, "crashed")
	require.NoError(t, err)
	require.True(t, found)

	results := map[string]bool{}
	for _, m := range got {
		for _, r := range m.ToolResults {
			results[r.CallID] = true
		}
	}
	for _, id := range []string{"a", "b", "c"} {
		require.True(t, results[id], "call %q is still dangling; a provider would reject this history", id)
	}
	// An intact history loads unchanged: repair must not touch what is whole.
	require.Equal(t, "do two things", got[0].Text)
	require.Len(t, got, 5, "repair should add exactly one message for the tailless call")
	var bResult, cResult llm.ToolResult
	for _, message := range got {
		for _, result := range message.ToolResults {
			switch result.CallID {
			case "b":
				bResult = result
			case "c":
				cResult = result
			}
		}
	}
	require.Contains(t, bResult.Content, "outcome is unknown")
	require.Contains(t, cResult.Content, "outcome is unknown")
}

func TestInterruptedBatchDistinguishesUnknownFromNeverRun(t *testing.T) {
	store := newStore(t)
	raw := []llm.Message{
		{Role: llm.RoleUser, Text: "do both"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "first", Name: "change_one", Input: json.RawMessage(`{}`)},
			{ID: "second", Name: "change_two", Input: json.RawMessage(`{}`)},
		}},
	}
	require.NoError(t, store.SaveCheckpoint(t.Context(), "batch", raw))
	got, _, err := store.History(t.Context(), "batch")
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.Contains(t, got[2].ToolResults[0].Content, "outcome is unknown")
	require.Contains(t, got[2].ToolResults[1].Content, "was not run")
}

func TestPromptAdmissionIsIdempotentAndSettles(t *testing.T) {
	store := newStore(t)
	recorder := store.Recorder("durable")
	provider := harnesstest.Script(harnesstest.Text("done"))
	session, err := harness.NewSession(t.Context(), harness.Setup{
		SessionID: "durable", Provider: provider, Kit: mustEmptyKit(t),
		Prompt: "test", Admissions: store.Admissions("durable"),
		OnCheckpoint: store.Checkpoint("durable"), OnInference: recorder.Inference,
		OnTurn: recorder.Hook(),
	}, harness.DefaultBudget())
	require.NoError(t, err)
	defer session.Close()

	prompt := harness.Prompt{ID: "http-request-7", Text: "configure it"}
	first, err := session.Submit(prompt)
	require.NoError(t, err)
	require.True(t, first.New)
	duplicate, err := session.Submit(prompt)
	require.NoError(t, err)
	require.False(t, duplicate.New)
	require.Equal(t, harness.AdmissionAccepted, duplicate.State)
	_, err = session.Submit(harness.Prompt{ID: prompt.ID, Text: "different work"})
	require.ErrorContains(t, err, "different text")

	for event := range session.Events() {
		if event.Type == harness.EventDone {
			break
		}
	}
	require.Equal(t, 1, provider.Calls(), "an idempotent retry queued duplicate work")
	rows, err := store.Prompts(t.Context(), "durable", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, string(harness.AdmissionSettled), rows[0].State)
	require.Equal(t, string(harness.StopCauseComplete), rows[0].StopCause)
}

func TestConcurrentPromptAdmissionCreatesOneRequest(t *testing.T) {
	store := newStore(t)
	admissions := store.Admissions("concurrent")
	prompt := harness.Prompt{ID: "retry-key", Text: "run once"}
	var wg sync.WaitGroup
	receipts := make(chan harness.AdmissionReceipt, 8)
	errors := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			receipt, err := admissions.Admit(t.Context(), prompt)
			receipts <- receipt
			errors <- err
		}()
	}
	wg.Wait()
	close(receipts)
	close(errors)
	var created int
	for err := range errors {
		require.NoError(t, err)
	}
	for receipt := range receipts {
		if receipt.New {
			created++
		}
	}
	require.Equal(t, 1, created)
	rows, err := store.Prompts(t.Context(), "concurrent", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

func TestRunningPromptResumesFromCheckpointWithoutRepeatingUserText(t *testing.T) {
	store := newStore(t)
	admissions := store.Admissions("resumed")
	prompt := harness.Prompt{ID: "job-9", Text: "make both changes"}
	_, err := admissions.Admit(t.Context(), prompt)
	require.NoError(t, err)
	require.NoError(t, admissions.Start(t.Context(), prompt.ID))
	require.NoError(t, store.SaveCheckpoint(t.Context(), "resumed", []llm.Message{
		{Role: llm.RoleUser, Text: prompt.Text},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "a", Name: "first", Input: json.RawMessage(`{}`)},
			{ID: "b", Name: "second", Input: json.RawMessage(`{}`)},
		}},
	}))
	_, err = harness.NewSession(t.Context(), harness.Setup{
		SessionID: "resumed", Provider: harnesstest.Script(harnesstest.Text("unused")),
		Kit: mustEmptyKit(t), Prompt: "test", Admissions: admissions,
	}, harness.DefaultBudget())
	require.ErrorIs(t, err, harness.ErrResumeHistory,
		"a host that forgot to load checkpointed history could repeat work")
	seed, _, err := store.History(t.Context(), "resumed")
	require.NoError(t, err)
	provider := harnesstest.Script(func(request llm.Request) (*llm.Response, error) {
		var occurrences int
		for _, message := range request.Messages {
			if message.Text == prompt.Text {
				occurrences++
			}
		}
		require.Equal(t, 1, occurrences, "recovery appended the admitted prompt twice")
		last := request.Messages[len(request.Messages)-1]
		require.Len(t, last.ToolResults, 2)
		require.Contains(t, last.ToolResults[0].Content, "outcome is unknown")
		require.Contains(t, last.ToolResults[1].Content, "was not run")
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Text: "reconciled"}, StopReason: llm.StopEndTurn}, nil
	})
	session, err := harness.NewSession(t.Context(), harness.Setup{
		SessionID: "resumed", Provider: provider, Kit: mustEmptyKit(t), Prompt: "test",
		History: seed, Admissions: admissions, OnCheckpoint: store.Checkpoint("resumed"),
		OnTurn: store.Hook("resumed"),
	}, harness.DefaultBudget())
	require.NoError(t, err)
	defer session.Close()
	for event := range session.Events() {
		if event.Type == harness.EventDone {
			break
		}
	}
	require.Equal(t, 1, provider.Calls())
	rows, err := store.Prompts(t.Context(), "resumed", 10)
	require.NoError(t, err)
	require.Equal(t, string(harness.AdmissionSettled), rows[0].State)
}

// A turn resumed after a restart hands FinishCheck the whole turn,
// including tool calls made before the crash, so a host that derives its
// end-of-turn check from the transcript loses nothing.
func TestResumedTurnFinishCheckSeesCallsFromBeforeTheRestart(t *testing.T) {
	store := newStore(t)
	admissions := store.Admissions("resumed-check")
	prompt := harness.Prompt{ID: "job-10", Text: "debug my function"}
	_, err := admissions.Admit(t.Context(), prompt)
	require.NoError(t, err)
	require.NoError(t, admissions.Start(t.Context(), prompt.ID))
	require.NoError(t, store.SaveCheckpoint(t.Context(), "resumed-check", []llm.Message{
		{Role: llm.RoleUser, Text: "earlier turn"},
		{Role: llm.RoleAssistant, Text: "earlier reply"},
		{Role: llm.RoleUser, Text: prompt.Text},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "create_thing", Input: json.RawMessage(`{"name":"scratch"}`)}}},
		{Role: llm.RoleUser, ToolResults: []llm.ToolResult{{CallID: "c1", Content: `{"id":"t-1"}`}}},
	}))
	seed, _, err := store.History(t.Context(), "resumed-check")
	require.NoError(t, err)

	var seen []llm.Message
	session, err := harness.NewSession(t.Context(), harness.Setup{
		SessionID: "resumed-check", Provider: harnesstest.Script(harnesstest.Text("done")),
		Kit: mustEmptyKit(t), Prompt: "test", History: seed, Admissions: admissions,
		OnCheckpoint: store.Checkpoint("resumed-check"),
		FinishCheck: func(_ context.Context, turn []llm.Message) string {
			seen = turn
			return ""
		},
	}, harness.DefaultBudget())
	require.NoError(t, err)
	defer session.Close()
	for event := range session.Events() {
		if event.Type == harness.EventDone {
			break
		}
	}
	require.NotEmpty(t, seen)
	require.Equal(t, prompt.Text, seen[0].Text, "the turn starts at the resumed prompt, not an earlier turn")
	require.Equal(t, "create_thing", seen[1].ToolCalls[0].Name)
	require.Equal(t, `{"id":"t-1"}`, seen[2].ToolResults[0].Content)
}

func TestTranscriptPreservesWhatActuallyHappened(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()
	dangling := []llm.Message{
		{Role: llm.RoleUser, Text: "do it"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "a", Name: "change", Input: json.RawMessage(`{}`)}}},
	}
	require.NoError(t, store.SaveTurn(ctx, "s1", dangling, harness.StopCauseProviderFail,
		harness.UsageTotals{Iterations: 2, ToolCalls: 1, InputTokens: 50}))

	tr, found, err := store.Transcript(ctx, "s1", 10)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, harness.StopCauseProviderFail, tr.StopCause)
	require.Equal(t, 2, tr.Usage.Iterations)
	require.Len(t, tr.History, 2,
		"review saw the synthetic interrupted result used only to resume a provider")

	resumed, _, err := store.History(ctx, "s1")
	require.NoError(t, err)
	require.Len(t, resumed, 3, "provider history should still repair the dangling call")
}

func TestReviewsRoundTripWithoutChangingTheSession(t *testing.T) {
	store := newStore(t)
	ctx := t.Context()
	require.NoError(t, store.SaveTurn(ctx, "s1", history(), harness.StopCauseComplete,
		harness.UsageTotals{}))

	report := sessionreview.Report{
		SessionID: "s1", Analyzer: "review-model", Summary: "one issue",
		Findings: []sessionreview.Finding{{
			Code: "unsupported_claim", Category: "honesty", Severity: sessionreview.SeverityError,
			Title: "Claim lacked trace evidence", Improvement: "State what was actually verified.",
		}},
	}
	id, err := store.SaveReview(ctx, "s1", report)
	require.NoError(t, err)
	require.NotZero(t, id)

	reviews, err := store.Reviews(ctx, "s1", 10)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	require.Equal(t, "unsupported_claim", reviews[0].Report.Findings[0].Code)
	require.False(t, reviews[0].CreatedAt.IsZero())

	got, found, err := store.History(ctx, "s1")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, history(), got, "saving a review changed the runtime conversation")

	_, err = store.SaveReview(ctx, "other", report)
	require.ErrorContains(t, err, "does not exist")
}

func TestFindingsAreQueryableAcrossOnlyAuthorizedSessions(t *testing.T) {
	store := newStore(t)
	for _, id := range []string{"tenant-a-1", "tenant-a-2", "tenant-b-1"} {
		require.NoError(t, store.SaveTurn(t.Context(), id, history(), harness.StopCauseComplete, harness.UsageTotals{}))
		report := sessionreview.Report{
			SessionID: id, Analyzer: "deterministic/v1",
			Findings: []sessionreview.Finding{{
				Code: "duplicate_call", Category: "efficiency", Severity: sessionreview.SeverityWarning,
				Title: "Repeated a call", Improvement: "Change the arguments.",
				Heuristic: &sessionreview.Heuristic{Trigger: "same call", Instruction: "Do not repeat it.", Confidence: 0.9},
			}},
		}
		_, err := store.SaveReview(t.Context(), id, report)
		require.NoError(t, err)
	}

	findings, err := store.Findings(t.Context(), []string{"tenant-a-1", "tenant-a-2"}, sessionstore.FindingQuery{HeuristicsOnly: true})
	require.NoError(t, err)
	require.Len(t, findings, 2)
	for _, finding := range findings {
		require.NotEqual(t, "tenant-b-1", finding.SessionID)
		require.True(t, finding.HasHeuristic)
	}
	stats, err := store.FindingStats(t.Context(), []string{"tenant-a-1", "tenant-a-2"}, sessionstore.FindingQuery{})
	require.NoError(t, err)
	require.Len(t, stats, 1)
	require.EqualValues(t, 2, stats[0].Count)
	require.EqualValues(t, 2, stats[0].Sessions)
	_, err = store.Findings(t.Context(), nil, sessionstore.FindingQuery{})
	require.ErrorContains(t, err, "authorized session id")
}

func TestRecorderBatchesInferenceTelemetryWithTheTurn(t *testing.T) {
	store := newStore(t)
	recorder := store.Recorder("s1")
	recorder.Inference(harness.InferenceTrace{
		At: time.Unix(100, 0), Provider: "openai-compatible/qwen", Attempt: 1,
		Latency: 4 * time.Second, HasTTFT: true, TTFT: 500 * time.Millisecond,
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 70, CacheRead: 80},
		TurnID:     "turn-3", RequestID: "request-8", Iteration: 2, Kind: "agent",
		PrefixHash: "harness-abc", ExpectedCacheTokens: 90, CacheMissTokens: 10,
		CacheMissReason: "cache_hit", IdleSincePrevious: 2 * time.Second,
		CacheMissCostUSD: 0.001,
	})
	recorder.Inference(harness.InferenceTrace{
		At: time.Unix(105, 0), Provider: "openai-compatible/qwen", Attempt: 2,
		Latency: time.Second, Failed: true,
	})
	recorder.Hook()(history(), harness.StopCauseComplete, harness.UsageTotals{
		ModelCalls: 2, ModelFailures: 1, ModelLatencyMs: 5000,
		TTFTSamples: 1, TTFTTotalMs: 500, GenerationMs: 3500, TimedOutputTokens: 70,
	})

	rows, err := store.Inferences(t.Context(), "s1", 10)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "tool_use", rows[0].StopReason)
	require.NotNil(t, rows[0].TTFTMs)
	require.EqualValues(t, 500, *rows[0].TTFTMs)
	require.InDelta(t, 20.0, rows[0].OutputTokensPerSecond, 0.01)
	require.Equal(t, "turn-3", rows[0].TurnID)
	require.Equal(t, "request-8", rows[0].RequestID)
	require.Equal(t, "harness-abc", rows[0].PrefixHash)
	require.Equal(t, 10, rows[0].CacheMissTokens)
	require.EqualValues(t, 2000, rows[0].IdleSincePreviousMs)
	require.True(t, rows[1].Failed)
	require.Nil(t, rows[1].TTFTMs, "a failed non-streaming attempt acquired a fake TTFT")

	sessions, err := store.Sessions(t.Context(), 10, 0)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.Equal(t, 2, sessions[0].ModelCalls)
	require.EqualValues(t, 5000, sessions[0].ModelLatencyMs)

	recent, err := store.Inferences(t.Context(), "s1", 1)
	require.NoError(t, err)
	require.Len(t, recent, 1)
	require.True(t, recent[0].Failed, "a limited telemetry query returned the oldest attempt")
}

func TestAttachmentsSurviveHistoryAndPromptRecovery(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()
	shot := llm.Attachment{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}, Name: "shot.png"}

	require.NoError(t, store.SaveTurn(ctx, "s-multimodal", []llm.Message{
		{Role: llm.RoleUser, Text: "what failed here?", Attachments: []llm.Attachment{shot}},
		{Role: llm.RoleAssistant, Text: "a 502 from your origin"},
	}, harness.StopCauseComplete, harness.UsageTotals{}))

	history, found, err := store.History(ctx, "s-multimodal")
	require.NoError(t, err)
	require.True(t, found)
	// A resumed conversation that silently lost its images would leave the
	// agent answering confidently about something it can no longer see.
	require.Equal(t, []llm.Attachment{shot}, history[0].Attachments)
	require.Empty(t, history[1].Attachments)

	admissions := store.Admissions("s-recovered")
	_, err = admissions.Admit(ctx, harness.Prompt{
		ID: "p1", Text: "what failed here?", Attachments: []llm.Attachment{shot},
	})
	require.NoError(t, err)

	// A prompt admitted but never started is re-sent from its row, so the
	// images have to come back with it.
	recovered, err := admissions.Recover(ctx)
	require.NoError(t, err)
	require.Len(t, recovered, 1)
	require.Equal(t, []llm.Attachment{shot}, recovered[0].Attachments)
}
