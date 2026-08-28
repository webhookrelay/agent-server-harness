package anthropicprov

import (
	"context"
	"fmt"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// InferStream implements llm.Streamer using Anthropic's Messages SSE stream.
// Text deltas are presented immediately; tool arguments and thinking blocks
// remain private until the SDK has accumulated a complete, valid Message.
func (p *Provider) InferStream(ctx context.Context, req llm.Request, onDelta func(string)) (*llm.Response, error) {
	params, err := p.params(req)
	if err != nil {
		return nil, err
	}
	stream := p.client.Messages.NewStreaming(ctx, params)
	defer stream.Close()

	message := &anthropic.Message{}
	for stream.Next() {
		event := stream.Current()
		if delta, ok := event.AsAny().(anthropic.ContentBlockDeltaEvent); ok &&
			delta.Delta.Type == "text_delta" && delta.Delta.Text != "" && onDelta != nil {
			onDelta(delta.Delta.Text)
		}
		if err := message.Accumulate(event); err != nil {
			return nil, fmt.Errorf("anthropicprov: accumulating stream: %w", err)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, classifyError(err)
	}
	return responseFromMessage(message)
}
