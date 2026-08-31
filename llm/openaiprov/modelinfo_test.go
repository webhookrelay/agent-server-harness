package openaiprov

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

func TestModelInfoComesFromDeploymentConfig(t *testing.T) {
	pricing := &llm.Pricing{InputPerMillion: 1.5, CacheReadPerMillion: 0.15}
	provider := New(Config{
		Model: "configured", MaxTokens: 4_000, ContextTokens: 64_000,
		ReasoningEffort: "medium", Pricing: pricing,
	})
	info := llm.Info(provider)
	require.Equal(t, 64_000, info.ContextTokens)
	require.Equal(t, 4_000, info.MaxOutputTokens)
	require.True(t, info.SupportsTools)
	require.True(t, info.SupportsReasoning)
	require.Equal(t, pricing, info.Pricing)
}
