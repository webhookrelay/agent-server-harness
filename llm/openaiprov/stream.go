package openaiprov

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// streamChunk is one SSE data frame of a chat.completion.chunk.
type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// InferStream implements llm.Streamer over SSE. The assembled Response is
// identical to what Infer would return; the only addition is that text
// reaches onDelta as it generates. Tool-call arguments stream too, but are
// never surfaced until complete — a half-received argument string is exactly
// the thing nothing should act on.
func (p *Provider) InferStream(ctx context.Context, req llm.Request, onDelta func(string)) (*llm.Response, error) {
	started := time.Now()
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = p.maxTokens
	}
	if err := validateRequestAttachments(req.Messages); err != nil {
		return nil, err
	}

	wreq := wireRequest{
		Model:               p.model,
		Messages:            toWireMessages(req.System, req.Messages),
		Tools:               toWireTools(req.Tools),
		MaxTokens:           maxTokens,
		ReasoningEffort:     p.effort,
		ThinkingTokenBudget: p.thinkingTokenBudget,
		PromptCacheKey:      req.CacheKey,
		Stream:              true,
		StreamOptions:       &wireStreamOptions{IncludeUsage: true},
	}
	body, err := json.Marshal(wreq)
	if err != nil {
		return nil, fmt.Errorf("openaiprov: encoding request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, llm.Retryable(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		err := fmt.Errorf("openaiprov: HTTP %d: %s", resp.StatusCode, clip(raw, 500))
		switch {
		case isOverflow(resp.StatusCode, raw):
			return nil, llm.ContextOverflow(err)
		case resp.StatusCode == 408, resp.StatusCode == 409, resp.StatusCode == 429,
			resp.StatusCode >= 500:
			if after, ok := retryAfter(resp.Header.Get("Retry-After")); ok {
				return nil, llm.RetryableAfter(err, after)
			}
			return nil, llm.Retryable(err)
		default:
			return nil, err
		}
	}

	return p.consumeStream(resp.Body, onDelta, started)
}

// consumeStream folds the SSE frames into one Response.
func (p *Provider) consumeStream(body io.Reader, onDelta func(string), started time.Time) (*llm.Response, error) {
	var text strings.Builder
	type callBuild struct {
		id   string
		name string
		args strings.Builder
	}
	calls := map[int]*callBuild{}
	finish := ""
	usage := llm.Usage{}
	var ttft time.Duration
	hasTTFT := false

	scanner := bufio.NewScanner(body)
	// Argument fragments can be long lines; the default 64K cap is too tight
	// for a fat tool call.
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return nil, fmt.Errorf("openaiprov: bad stream chunk: %w (%s)", err, clipStrN(payload, 200))
		}
		if chunk.Error != nil {
			return nil, fmt.Errorf("openaiprov: stream error: %s", chunk.Error.Message)
		}
		if chunk.Usage != nil {
			usage.InputTokens = chunk.Usage.PromptTokens
			usage.OutputTokens = chunk.Usage.CompletionTokens
			usage.CacheRead = chunk.Usage.PromptTokensDetails.CachedTokens
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		if !hasTTFT && (choice.Delta.Content != "" || choice.Delta.ReasoningContent != "" ||
			len(choice.Delta.ToolCalls) > 0) {
			ttft, hasTTFT = time.Since(started), true
		}
		if choice.FinishReason != "" {
			finish = choice.FinishReason
		}
		if choice.Delta.Content != "" {
			text.WriteString(choice.Delta.Content)
			if onDelta != nil {
				onDelta(choice.Delta.Content)
			}
		}
		for _, tc := range choice.Delta.ToolCalls {
			b, ok := calls[tc.Index]
			if !ok {
				b = &callBuild{}
				calls[tc.Index] = b
			}
			if tc.ID != "" {
				b.id = tc.ID
			}
			if tc.Function.Name != "" {
				b.name += tc.Function.Name
			}
			b.args.WriteString(tc.Function.Arguments)
		}
	}
	if err := scanner.Err(); err != nil {
		// A stream cut mid-flight is transport trouble, worth another try.
		return nil, llm.Retryable(fmt.Errorf("openaiprov: stream interrupted: %w", err))
	}

	msg := llm.Message{Role: llm.RoleAssistant, Text: text.String()}
	indexes := make([]int, 0, len(calls))
	for i := range calls {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	for _, i := range indexes {
		b := calls[i]
		args := strings.TrimSpace(b.args.String())
		if args == "" {
			args = "{}"
		}
		msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{
			ID: b.id, Name: b.name, Input: json.RawMessage(args),
		})
	}

	out := &llm.Response{
		Message:    msg,
		StopReason: fromFinishReason(finish, len(msg.ToolCalls) > 0),
		Usage:      usage,
		Timing:     llm.Timing{TTFT: ttft, HasTTFT: hasTTFT},
	}
	if msg.Text == "" && len(msg.ToolCalls) == 0 && out.StopReason != llm.StopRefusal {
		return out, llm.ErrNoContent
	}
	return out, nil
}
