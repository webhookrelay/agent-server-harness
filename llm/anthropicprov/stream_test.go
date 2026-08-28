package anthropicprov

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

func TestStreamAssemblesTheFullTurn(t *testing.T) {
	var sawStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		sawStream, _ = body["stream"].(bool)

		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`event: message_start\ndata: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1}}}\n\n`,
			`event: content_block_start\ndata: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}\n\n`,
			`event: content_block_delta\ndata: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}\n\n`,
			`event: content_block_delta\ndata: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}\n\n`,
			`event: content_block_stop\ndata: {"type":"content_block_stop","index":0}\n\n`,
			`event: message_delta\ndata: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}\n\n`,
			`event: message_stop\ndata: {"type":"message_stop"}\n\n`,
		}
		for _, frame := range frames {
			_, _ = w.Write([]byte(strings.ReplaceAll(frame, `\n`, "\n")))
		}
	}))
	t.Cleanup(srv.Close)

	p := New(Config{
		APIKey:     "test-key",
		Model:      "claude-test",
		BaseURL:    srv.URL + "/",
		HTTPClient: srv.Client(),
	})
	var deltas []string
	resp, err := p.InferStream(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	}, func(delta string) { deltas = append(deltas, delta) })
	require.NoError(t, err)
	require.True(t, sawStream)
	require.Equal(t, "Hello", strings.Join(deltas, ""))
	require.Equal(t, "Hello", resp.Message.Text)
	require.Equal(t, llm.StopEndTurn, resp.StopReason)
	require.Equal(t, 12, resp.Usage.InputTokens)
	require.Equal(t, 3, resp.Usage.OutputTokens)
	require.True(t, resp.Timing.HasTTFT)
	require.GreaterOrEqual(t, resp.Timing.TTFT, time.Duration(0))
}
