package openaiprov

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// The mapping between the harness's message shape and OpenAI roles is what
// this package decides; the tests pin it. Everything else — whether a given
// server honours max_tokens, say — is the server's problem.

func serve(t *testing.T, status int, body string, captured *map[string]any) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if captured != nil {
			raw, _ := io.ReadAll(r.Body)
			*captured = map[string]any{}
			_ = json.Unmarshal(raw, captured)
			(*captured)["_auth"] = r.Header.Get("Authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "glm-test"})
}

const toolCallBody = `{
  "choices": [{
    "message": {
      "content": "",
      "tool_calls": [{"id": "call-1", "type": "function",
        "function": {"name": "relay_buckets", "arguments": "{\"x\":1}"}}]
    },
    "finish_reason": "tool_calls"
  }],
  "usage": {"prompt_tokens": 10, "completion_tokens": 5}
}`

func TestToolCallsAndResultsRoundTrip(t *testing.T) {
	var captured map[string]any
	p := serve(t, 200, toolCallBody, &captured)
	p.effort = "low"
	p.thinkingTokenBudget = 256

	resp, err := p.Infer(context.Background(), llm.Request{
		System:   "be brief",
		CacheKey: "ses-42",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Text: "list my buckets"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "prev-1", Name: "relay_account", Input: json.RawMessage(`{}`)},
			}},
			{Role: llm.RoleUser, ToolResults: []llm.ToolResult{
				{CallID: "prev-1", Content: "plan: eval"},
			}},
		},
		Tools: []llm.ToolDef{{Name: "relay_buckets", Description: "list buckets"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("a tool-call turn mapped to %s", resp.StopReason)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Name != "relay_buckets" {
		t.Fatalf("tool call lost in mapping: %+v", resp.Message)
	}
	if string(resp.Message.ToolCalls[0].Input) != `{"x":1}` {
		t.Fatalf("arguments string was not preserved as raw JSON: %s", resp.Message.ToolCalls[0].Input)
	}
	if resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 5 {
		t.Fatalf("usage lost: %+v", resp.Usage)
	}

	if captured["_auth"] != "Bearer sk-test" {
		t.Fatalf("token not sent as a bearer: %v", captured["_auth"])
	}
	// The cache key must reach the wire: it groups requests with a reusable
	// common prefix on a load-balanced server.
	if captured["prompt_cache_key"] != "ses-42" {
		t.Fatalf("prompt_cache_key not sent: %v", captured["prompt_cache_key"])
	}
	if captured["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort not sent: %v", captured["reasoning_effort"])
	}
	if captured["thinking_token_budget"] != float64(256) {
		t.Fatalf("thinking_token_budget not sent: %v", captured["thinking_token_budget"])
	}
	msgs := captured["messages"].([]any)
	roles := make([]string, 0, len(msgs))
	for _, m := range msgs {
		roles = append(roles, m.(map[string]any)["role"].(string))
	}
	// A harness user message carrying a tool result must become a "tool" role
	// message, not a user message: servers reject results framed any other way.
	want := []string{"system", "user", "assistant", "tool"}
	if len(roles) != len(want) {
		t.Fatalf("wire roles %v, want %v", roles, want)
	}
	for i := range want {
		if roles[i] != want[i] {
			t.Fatalf("wire roles %v, want %v", roles, want)
		}
	}
	tool := msgs[3].(map[string]any)
	if tool["tool_call_id"] != "prev-1" || tool["content"] != "plan: eval" {
		t.Fatalf("tool result mis-framed: %v", tool)
	}
}

func TestServerErrorsAreClassified(t *testing.T) {
	p := serve(t, 500, `{"error":{"message":"boom"}}`, nil)
	_, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err == nil || !llm.IsRetryable(err) {
		t.Fatalf("a 500 should be retryable, got %v", err)
	}

	p = serve(t, 400, `{"error":{"message":"bad request"}}`, nil)
	_, err = p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err == nil || llm.IsRetryable(err) {
		t.Fatalf("a 400 must be terminal, got %v", err)
	}
}

func TestRetryAfterHeaderIsHonored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	t.Cleanup(srv.Close)
	p := New(Config{BaseURL: srv.URL, Model: "glm-test"})

	_, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if !llm.IsRetryable(err) {
		t.Fatalf("429 not retryable: %v", err)
	}
	if delay, ok := llm.RetryDelay(err); !ok || delay != 7*time.Second {
		t.Fatalf("the server's Retry-After was ignored: %v %v", delay, ok)
	}
}

// Overflow must be terminal AND typed: retrying replays the same too-large
// request, and the caller needs to know compaction is the fix.
func TestContextOverflowIsTypedAndNotRetryable(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{400, `{"error":{"message":"This model's maximum context length is 32768 tokens...","code":"context_length_exceeded"}}`},
		{413, `{"error":{"message":"request too large"}}`},
	} {
		p := serve(t, tc.status, tc.body, nil)
		_, err := p.Infer(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
		})
		if !llm.IsContextOverflow(err) {
			t.Fatalf("HTTP %d %q not classified as overflow: %v", tc.status, tc.body, err)
		}
		if llm.IsRetryable(err) {
			t.Fatalf("an overflow was marked retryable; it would replay forever")
		}
	}

	// An ordinary 400 stays a plain terminal error.
	p := serve(t, 400, `{"error":{"message":"bad tool schema"}}`, nil)
	_, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if llm.IsContextOverflow(err) {
		t.Fatalf("a plain 400 was misread as overflow: %v", err)
	}
}

func TestEmptyTurnIsFlagged(t *testing.T) {
	p := serve(t, 200, `{"choices":[{"message":{"content":""},"finish_reason":"stop"}],"usage":{}}`, nil)
	_, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if !errors.Is(err, llm.ErrNoContent) {
		t.Fatalf("an empty turn should surface ErrNoContent, got %v", err)
	}
}

func TestMissingArgumentsBecomeAnEmptyObject(t *testing.T) {
	body := `{"choices":[{"message":{"content":"","tool_calls":[{"id":"c","type":"function",
	  "function":{"name":"relay_account","arguments":""}}]},"finish_reason":"tool_calls"}],"usage":{}}`
	p := serve(t, 200, body, nil)
	resp, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// json.RawMessage("") would poison the history on the next request.
	if string(resp.Message.ToolCalls[0].Input) != "{}" {
		t.Fatalf("empty arguments not normalised: %q", resp.Message.ToolCalls[0].Input)
	}
}

const plainBody = `{"choices":[{"message":{"content":"I see a 502 in the screenshot"},
  "finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`

func TestAttachmentsBecomeContentPartsAndTextStaysAString(t *testing.T) {
	var captured map[string]any
	p := serve(t, 200, plainBody, &captured)

	_, err := p.Infer(context.Background(), llm.Request{
		System: "you are a test agent",
		Messages: []llm.Message{{
			Role: llm.RoleUser, Text: "what failed here?",
			Attachments: []llm.Attachment{{
				MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}, Name: "shot.png",
			}},
		}},
	})
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}

	messages := captured["messages"].([]any)
	// The system message keeps the plain-string form, so the cached prefix is
	// byte-identical to a text-only conversation.
	if _, ok := messages[0].(map[string]any)["content"].(string); !ok {
		t.Fatalf("system content should stay a string, got %T", messages[0].(map[string]any)["content"])
	}

	parts := messages[1].(map[string]any)["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("want image part then text part, got %d parts", len(parts))
	}
	image := parts[0].(map[string]any)
	if image["type"] != "image_url" {
		t.Fatalf("images come first, got %v", image["type"])
	}
	url := image["image_url"].(map[string]any)["url"].(string)
	// A data URL, never a link: the harness does not ask a provider to fetch
	// anything on its behalf, because that request skips our dialer.
	if want := "data:image/png;base64,iVBORw=="; url != want {
		t.Fatalf("url = %q, want %q", url, want)
	}
	if text := parts[1].(map[string]any); text["type"] != "text" || text["text"] != "what failed here?" {
		t.Fatalf("text part = %v", text)
	}
}

func TestTextOnlyMessagesKeepTheStringWireForm(t *testing.T) {
	var captured map[string]any
	p := serve(t, 200, plainBody, &captured)

	_, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hello"}},
	})
	if err != nil {
		t.Fatalf("Infer: %v", err)
	}
	messages := captured["messages"].([]any)
	if content, ok := messages[0].(map[string]any)["content"].(string); !ok || content != "hello" {
		t.Fatalf("a text-only turn must not change shape, got %#v", messages[0])
	}
}

func TestAnUnsendableAttachmentFailsTheRequest(t *testing.T) {
	p := serve(t, 200, plainBody, nil)
	_, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{
			Role: llm.RoleUser, Text: "look",
			Attachments: []llm.Attachment{{MediaType: "text/csv", Data: []byte("a,b")}},
		}},
	})
	if err == nil {
		t.Fatal("an unsupported media type must fail loudly, not be dropped")
	}
}

// Invariant 8: a turn truncated at max_tokens with pending tool calls must
// report StopMaxTokens — never StopToolUse — so half-written calls never run.
func TestTruncatedAndFilteredToolCallsPreserveStopReason(t *testing.T) {
	truncated := `{"choices":[{"message":{"content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"relay_buckets","arguments":"{\"name\":\"trun"}}]},"finish_reason":"length"}],"usage":{}}`
	p := serve(t, 200, truncated, nil)
	resp, err := p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != llm.StopMaxTokens {
		t.Fatalf("truncated turn with tool calls mapped to %s, want %s", resp.StopReason, llm.StopMaxTokens)
	}

	filtered := `{"choices":[{"message":{"content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"relay_buckets","arguments":"{}"}}]},"finish_reason":"content_filter"}],"usage":{}}`
	p = serve(t, 200, filtered, nil)
	resp, err = p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != llm.StopRefusal {
		t.Fatalf("filtered turn with tool calls mapped to %s, want %s", resp.StopReason, llm.StopRefusal)
	}

	emptyFiltered := `{"choices":[{"message":{"content":""},"finish_reason":"content_filter"}],"usage":{}}`
	p = serve(t, 200, emptyFiltered, nil)
	resp, err = p.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatalf("empty content_filter must surface StopRefusal, not error: %v", err)
	}
	if resp.StopReason != llm.StopRefusal {
		t.Fatalf("empty filtered turn mapped to %s, want %s", resp.StopReason, llm.StopRefusal)
	}
}
