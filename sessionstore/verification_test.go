package sessionstore

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

func openSQLite(t *testing.T) *Store {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	store, err := New(db)
	require.NoError(t, err)
	return store
}

func TestGuardRecordsToolCallEvenWhenCallContextIsCanceled(t *testing.T) {
	store := openSQLite(t)

	tool := harness.Tool{
		Name: "slow_tool", Purpose: "slow", Params: harness.NoParams(),
		Needs: harness.Need(harness.DomainDocs, harness.See),
		Invoke: func(ctx context.Context, _ json.RawMessage) (harness.Output, error) {
			return harness.Output{}, ctx.Err()
		},
	}
	kit, err := harness.NewKit([]harness.Tool{tool})
	require.NoError(t, err)
	kit = kit.Guarded(store.Guard("ses-canceled"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := kit.Run(ctx, harness.Call{Tool: "slow_tool", Grant: harness.Advisor})
	require.True(t, out.Failed)

	rows, err := store.ToolCalls(context.Background(), "ses-canceled", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1, "cancelled tool call must still be recorded in audit table")
	require.Equal(t, "slow_tool", rows[0].Tool)
	require.True(t, rows[0].Failed)
}

func TestAdmitRejectsSamePromptIDWithDifferentAttachments(t *testing.T) {
	store := openSQLite(t)
	adm := store.Admissions("ses-attach-idemp")

	first := harness.Prompt{
		ID:          "req-1",
		Text:        "describe this",
		Attachments: []llm.Attachment{{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "a.png"}},
	}
	receipt, err := adm.Admit(context.Background(), first)
	require.NoError(t, err)
	require.True(t, receipt.New)

	// Replaying identical text + identical attachments succeeds idempotently.
	again, err := adm.Admit(context.Background(), first)
	require.NoError(t, err)
	require.False(t, again.New)

	// Replaying identical text with different attachment bytes must be rejected.
	different := first
	different.Attachments = []llm.Attachment{{MediaType: "image/png", Data: []byte{9, 9, 9}, Name: "b.png"}}
	_, err = adm.Admit(context.Background(), different)
	require.ErrorContains(t, err, "different attachments")
}

// TestCrashRecoveryInvariantsAcrossEveryBatchCut exhaustively checks every
// crash point k in [0..N] of a sequential N-call batch persisted via
// Admissions + SaveCheckpoint and reloaded via History.
func TestCrashRecoveryInvariantsAcrossEveryBatchCut(t *testing.T) {
	const batchSize = 5
	for cut := 0; cut <= batchSize; cut++ {
		t.Run(fmt.Sprintf("crash_after_%d_results", cut), func(t *testing.T) {
			store := openSQLite(t)
			sid := fmt.Sprintf("ses-cut-%d", cut)
			adm := store.Admissions(sid)
			_, err := adm.Admit(context.Background(), harness.Prompt{ID: "p1", Text: "run batch"})
			require.NoError(t, err)
			require.NoError(t, adm.Start(context.Background(), "p1"))

			calls := make([]llm.ToolCall, batchSize)
			for i := range batchSize {
				calls[i] = llm.ToolCall{
					ID:    fmt.Sprintf("call-%d", i),
					Name:  fmt.Sprintf("tool_%d", i),
					Input: json.RawMessage(`{}`),
				}
			}
			history := []llm.Message{
				{Role: llm.RoleUser, Text: "run batch"},
				{Role: llm.RoleAssistant, ToolCalls: calls},
			}
			if cut > 0 {
				partial := make([]llm.ToolResult, cut)
				for i := range cut {
					partial[i] = llm.ToolResult{CallID: calls[i].ID, Content: fmt.Sprintf("ok-%d", i)}
				}
				history = append(history, llm.Message{Role: llm.RoleUser, ToolResults: partial})
			}
			require.NoError(t, store.SaveCheckpoint(context.Background(), sid, history))

			repaired, found, err := store.History(context.Background(), sid)
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, repaired, 3)

			results := repaired[2].ToolResults
			require.Len(t, results, batchSize, "every tool call must have an answer")
			for i := range batchSize {
				require.Equal(t, calls[i].ID, results[i].CallID)
				switch {
				case i < cut:
					require.False(t, results[i].IsError)
					require.Equal(t, fmt.Sprintf("ok-%d", i), results[i].Content)
				case i == cut:
					require.True(t, results[i].IsError)
					require.Contains(t, results[i].Content, "outcome is unknown")
				default:
					require.True(t, results[i].IsError)
					require.Contains(t, results[i].Content, "was not run")
				}
			}

			// Repair must be idempotent.
			require.Equal(t, repaired, repairHistory(repaired))

			// Recovery must mark prompt for resume without duplicating user text.
			recovered, err := adm.Recover(context.Background())
			require.NoError(t, err)
			require.Len(t, recovered, 1)
			require.True(t, recovered[0].Resume)
		})
	}
}

func FuzzRepairHistory(f *testing.F) {
	f.Add(uint8(3), uint8(1))
	f.Add(uint8(5), uint8(0))
	f.Add(uint8(2), uint8(2))
	f.Fuzz(func(t *testing.T, nCalls, nAnswered uint8) {
		n := int(nCalls % 8)
		a := int(nAnswered % 8)
		if a > n {
			a = n
		}
		calls := make([]llm.ToolCall, n)
		for i := range n {
			calls[i] = llm.ToolCall{ID: fmt.Sprintf("c%d", i), Name: "t", Input: json.RawMessage(`{}`)}
		}
		msgs := []llm.Message{
			{Role: llm.RoleUser, Text: "go"},
			{Role: llm.RoleAssistant, Text: "calling", ToolCalls: calls},
		}
		if a > 0 {
			res := make([]llm.ToolResult, a)
			for i := range a {
				res[i] = llm.ToolResult{CallID: calls[i].ID, Content: "ok"}
			}
			msgs = append(msgs, llm.Message{Role: llm.RoleUser, ToolResults: res})
		}
		repaired := repairHistory(msgs)
		if n > 0 {
			if len(repaired) != 3 || len(repaired[2].ToolResults) != n {
				t.Fatalf("expected %d results for %d calls, got %+v", n, n, repaired)
			}
		}
		// Idempotence check.
		second := repairHistory(repaired)
		if len(second) != len(repaired) {
			t.Fatalf("repairHistory not idempotent")
		}
	})
}
