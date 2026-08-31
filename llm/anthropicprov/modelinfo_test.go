package anthropicprov

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

func TestModelInfoComesFromDeploymentConfig(t *testing.T) {
	pricing := &llm.Pricing{InputPerMillion: 3, CacheReadPerMillion: 0.3}
	provider := New(Config{Model: "configured", MaxTokens: 8_000, ContextTokens: 200_000, Pricing: pricing})
	info := llm.Info(provider)
	require.Equal(t, 200_000, info.ContextTokens)
	require.Equal(t, 8_000, info.MaxOutputTokens)
	require.True(t, info.SupportsTools)
	require.True(t, info.SupportsReasoning)
	require.Equal(t, pricing, info.Pricing)
}
