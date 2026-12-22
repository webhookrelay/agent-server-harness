package openaiprov

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/webhookrelay/agent-server-harness/llm"
)

func sseServer(t *testing.T, frames ...string) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = w.Write([]byte("data: " + f + "\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)
	return New(Config{BaseURL: srv.URL, Model: "glm-test"})
}

// The stream must deliver deltas in order AND assemble the same Response the
// non-streaming path returns — text, tool calls with concatenated argument
// fragments, and the usage from the final frame.
func TestStreamAssemblesTheFullTurn(t *testing.T) {
	p := sseServer(t,
		`{"choices":[{"delta":{"content":"Hel"}}]}`,
		`{"choices":[{"delta":{"content":"lo"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"relay_buckets","arguments":"{\"na"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"me\":\"x\"}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":40}}}`,
	)

	var deltas []string
	resp, err := p.InferStream(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	}, func(d string) { deltas = append(deltas, d) })
	if err != nil {
		t.Fatal(err)
	}

	if strings.Join(deltas, "") != "Hello" {
		t.Fatalf("deltas out of order or lost: %v", deltas)
	}
	if resp.Message.Text != "Hello" {
		t.Fatalf("assembled text wrong: %q", resp.Message.Text)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("tool call lost: %+v", resp.Message)
	}
	call := resp.Message.ToolCalls[0]
	if call.ID != "c1" || call.Name != "relay_buckets" || string(call.Input) != `{"name":"x"}` {
		t.Fatalf("argument fragments not reassembled: %+v", call)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("finish reason lost: %s", resp.StopReason)
	}
	if resp.Usage.InputTokens != 50 || resp.Usage.CacheRead != 40 {
		t.Fatalf("usage from the final frame lost: %+v", resp.Usage)
	}
	if !resp.Timing.HasTTFT || resp.Timing.TTFT < 0 {
		t.Fatalf("streaming response lost TTFT: %+v", resp.Timing)
	}
}

func TestToolOnlyStreamStillMeasuresTTFT(t *testing.T) {
	p := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"relay_buckets","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	resp, err := p.InferStream(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Timing.HasTTFT {
		t.Fatal("tool-call tokens did not start TTFT")
	}
}

func TestStreamErrorsAreClassifiedLikeInferErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	t.Cleanup(srv.Close)
	p := New(Config{BaseURL: srv.URL, Model: "glm-test"})

	_, err := p.InferStream(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	}, nil)
	if !llm.IsRetryable(err) {
		t.Fatalf("streaming 429 not retryable: %v", err)
	}
}

func TestStreamRequestsUsageAccounting(t *testing.T) {
	var sawStream, sawUsage bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = readJSONBody(r, &req)
		sawStream, _ = req["stream"].(bool)
		if opts, ok := req["stream_options"].(map[string]any); ok {
			sawUsage, _ = opts["include_usage"].(bool)
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(srv.Close)
	p := New(Config{BaseURL: srv.URL, Model: "glm-test"})

	if _, err := p.InferStream(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if !sawStream || !sawUsage {
		t.Fatalf("stream=%v include_usage=%v; without both, usage silently vanishes", sawStream, sawUsage)
	}
}

func readJSONBody(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func TestStreamValidatesAttachments(t *testing.T) {
	p := sseServer(t, `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
	_, err := p.InferStream(context.Background(), llm.Request{
		Messages: []llm.Message{{
			Role:        llm.RoleUser,
			Text:        "look",
			Attachments: []llm.Attachment{{MediaType: "text/csv", Data: []byte("a,b")}},
		}},
	}, nil)
	if err == nil {
		t.Fatal("InferStream must validate attachments just like Infer")
	}
}

func TestStreamTruncatedToolCallReportsStopMaxTokens(t *testing.T) {
	p := sseServer(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"relay_buckets","arguments":"{\"name\":\"half"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
	)
	resp, err := p.InferStream(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != llm.StopMaxTokens {
		t.Fatalf("truncated streamed tool call mapped to %s, want %s", resp.StopReason, llm.StopMaxTokens)
	}

	p = sseServer(t, `{"choices":[{"delta":{},"finish_reason":"content_filter"}]}`)
	resp, err = p.InferStream(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	}, nil)
	if err != nil {
		t.Fatalf("empty streamed content_filter must surface StopRefusal, not error: %v", err)
	}
	if resp.StopReason != llm.StopRefusal {
		t.Fatalf("empty streamed filtered turn mapped to %s, want %s", resp.StopReason, llm.StopRefusal)
	}
}

func FuzzConsumeStream(f *testing.F) {
	f.Add("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	f.Add("data: not-json\n\n")
	f.Add(": keep-alive\n\n")
	p := New(Config{BaseURL: "http://example.invalid", Model: "fuzz"})
	f.Fuzz(func(t *testing.T, payload string) {
		_, _ = p.consumeStream(strings.NewReader(payload), func(string) {}, time.Now())
	})
}
