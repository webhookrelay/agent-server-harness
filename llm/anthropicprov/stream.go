package anthropicprov

import (
	"context"
	"fmt"
	"time"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// InferStream implements llm.Streamer using Anthropic's Messages SSE stream.
// Text deltas are presented immediately; tool arguments and thinking blocks
// remain private until the SDK has accumulated a complete, valid Message.
func (p *Provider) InferStream(ctx context.Context, req llm.Request, onDelta func(string)) (*llm.Response, error) {
	started := time.Now()
	params, err := p.params(req)
	if err != nil {
		return nil, err
	}
	stream := p.client.Messages.NewStreaming(ctx, params)
	defer stream.Close()

	message := &anthropic.Message{}
	var ttft time.Duration
	hasTTFT := false
	for stream.Next() {
		event := stream.Current()
		if delta, ok := event.AsAny().(anthropic.ContentBlockDeltaEvent); ok {
			if !hasTTFT {
				ttft, hasTTFT = time.Since(started), true
			}
			if delta.Delta.Type == "text_delta" && delta.Delta.Text != "" && onDelta != nil {
				onDelta(delta.Delta.Text)
			}
		}
		if err := message.Accumulate(event); err != nil {
			return nil, fmt.Errorf("anthropicprov: accumulating stream: %w", err)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, classifyError(err)
	}
	resp, err := responseFromMessage(message)
	if resp != nil {
		resp.Timing = llm.Timing{TTFT: ttft, HasTTFT: hasTTFT}
	}
	return resp, err
}
