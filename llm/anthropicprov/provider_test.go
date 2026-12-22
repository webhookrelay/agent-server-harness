package anthropicprov

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

func TestNoHiddenSDKRetriesAndRetryAfterIsHonored(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "6")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
	}))
	t.Cleanup(srv.Close)

	p := New(Config{
		APIKey:     "test-key",
		Model:      "claude-test",
		BaseURL:    srv.URL + "/",
		HTTPClient: srv.Client(),
	})
	_, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	require.Error(t, err)
	require.EqualValues(t, 1, hits.Load(), "SDK must not retry silently behind the harness loop")
	require.True(t, llm.IsRetryable(err))
	delay, ok := llm.RetryDelay(err)
	require.True(t, ok, "Retry-After header must be propagated")
	require.Equal(t, 6*time.Second, delay)
}

func TestToAnthropicToolsPreservesExtraSchemaKeywords(t *testing.T) {
	rawSchema := json.RawMessage(`{
		"type": "object",
		"properties": {"id": {"type": "string"}},
		"required": ["id"],
		"additionalProperties": false,
		"$defs": {"Item": {"type": "string"}}
	}`)
	tools := toAnthropicTools([]llm.ToolDef{{
		Name: "mcp_tool", Description: "bridged", Schema: rawSchema,
	}})
	require.Len(t, tools, 1)

	encoded, err := json.Marshal(tools[0])
	require.NoError(t, err)
	var decoded struct {
		InputSchema map[string]any `json:"input_schema"`
	}
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, false, decoded.InputSchema["additionalProperties"])
	require.Contains(t, decoded.InputSchema, "$defs")
}

func TestResponseUsageNormalizesTotalPromptTokens(t *testing.T) {
	var msg anthropic.Message
	err := json.Unmarshal([]byte(`{
		"id": "msg_1",
		"type": "message",
		"role": "assistant",
		"model": "claude-test",
		"stop_reason": "end_turn",
		"content": [{"type": "text", "text": "ok"}],
		"usage": {
			"input_tokens": 5000,
			"output_tokens": 100,
			"cache_read_input_tokens": 3000,
			"cache_creation_input_tokens": 1000
		}
	}`), &msg)
	require.NoError(t, err)

	resp, err := responseFromMessage(&msg)
	require.NoError(t, err)
	require.Equal(t, 9000, resp.Usage.InputTokens)
	require.Equal(t, 9000, resp.Usage.PromptTokens())
	require.InDelta(t, 3000.0/9000.0, resp.Usage.CacheHitRate(), 0.0001)
}
