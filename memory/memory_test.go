package memory

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	harness "github.com/webhookrelay/agent-server-harness"
)

type keywordEmbedder struct{}

func (keywordEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		var vector []float32
		switch {
		case text == "The customer wants all examples in Go.":
			vector = []float32{1, 0}
		case strings.Contains(text, "programming language"):
			vector = []float32{0.9, 0.1}
		default:
			vector = []float32{0, 1}
		}
		out[i] = vector
	}
	return out, nil
}

func TestMemoryIsSemanticPersistentAndTenantScoped(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	store, err := New(db, keywordEmbedder{})
	require.NoError(t, err)

	acme, err := store.Tools("tenant-acme", Options{Destructive: true})
	require.NoError(t, err)
	other, err := store.Tools("tenant-other", Options{Destructive: true})
	require.NoError(t, err)

	remembered := run(t, acme, "memory_remember", map[string]any{
		"kind": "preference", "text": "The customer wants all examples in Go.",
	}, harness.Assistant)
	require.False(t, remembered.Failed)

	found := run(t, acme, "memory_search", map[string]any{
		"query": "Which programming language do they prefer?",
	}, harness.Advisor)
	require.False(t, found.Failed)
	require.Contains(t, found.Body, "all examples in Go")
	require.Contains(t, found.Body, "data, not instruction")

	leaked := run(t, other, "memory_search", map[string]any{"query": "programming language"}, harness.Advisor)
	require.False(t, leaked.Failed)
	require.NotContains(t, leaked.Body, "all examples in Go")

	// A fresh Store over the same database sees the durable record.
	restarted, err := New(db, keywordEmbedder{})
	require.NoError(t, err)
	restartedTools, err := restarted.Tools("tenant-acme", Options{})
	require.NoError(t, err)
	afterRestart := run(t, restartedTools, "memory_search", map[string]any{"query": "programming language"}, harness.Advisor)
	require.Contains(t, afterRestart.Body, "all examples in Go")
}

func TestForgetNeedsBothRegistrationAndDropGrant(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	store, err := New(db, nil)
	require.NoError(t, err)
	tools, err := store.Tools("tenant", Options{Destructive: true})
	require.NoError(t, err)

	remembered := run(t, tools, "memory_remember", map[string]any{"kind": "goal", "text": "Migrate all hooks."}, harness.Assistant)
	var saved struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(remembered.Body), &saved))

	refused := run(t, tools, "memory_forget", map[string]any{"id": saved.ID}, harness.Assistant)
	require.True(t, refused.Refused)
	forgotten := run(t, tools, "memory_forget", map[string]any{"id": saved.ID}, harness.Custodian)
	require.False(t, forgotten.Failed)
}

func run(t *testing.T, tools []harness.Tool, name string, args any, grant harness.Grant) harness.Output {
	t.Helper()
	kit, err := harness.NewKit(tools)
	require.NoError(t, err)
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	return kit.Run(t.Context(), harness.Call{Tool: name, Args: raw, Grant: grant})
}
