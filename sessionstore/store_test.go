package sessionstore_test

import (
	"context"
	"encoding/json"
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
	store, err := sessionstore.New(db)
	require.NoError(t, err)
	return store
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
	kit.Run(ctx, harness.Call{Tool: "reader", Args: json.RawMessage(`{}`), Grant: allowed})
	kit.Run(ctx, harness.Call{Tool: "reader", Args: json.RawMessage(`{}`), Grant: harness.NewGrant("none")})

	calls, err := store.ToolCalls(ctx, "s1", 10)
	require.NoError(t, err)
	require.Len(t, calls, 2)
	require.False(t, calls[0].Refused)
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
	_, err := store.SaveReview(ctx, "s1", sessionreview.Inspect(sessionreview.Transcript{ID: "s1"}))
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

func TestRecorderBatchesInferenceTelemetryWithTheTurn(t *testing.T) {
	store := newStore(t)
	recorder := store.Recorder("s1")
	recorder.Inference(harness.InferenceTrace{
		At: time.Unix(100, 0), Provider: "openai-compatible/qwen", Attempt: 1,
		Latency: 4 * time.Second, HasTTFT: true, TTFT: 500 * time.Millisecond,
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 70, CacheRead: 80},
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
