package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// CompactPolicy shrinks history as a conversation approaches the model's
// context window, so a long session degrades into a summary instead of an
// overflow error. Nil (the default) disables compaction: the harness never
// assumes it knows the model's window.
//
// The recipe follows what opencode converged on: trigger with headroom to
// spare, keep a recent tail verbatim, summarize the rest into an anchored
// template that merges any earlier summary, and splice the result in as an
// ordinary exchange. Cuts are always at a balanced message boundary: an old
// user turn or the start of a completed assistant/tool-result iteration.
type CompactPolicy struct {
	// ContextTokens is the model's context window. Required.
	ContextTokens int
	// Reserve is headroom kept free below the window, so compaction happens
	// before the wall, not at it. Zero means min(20000, a quarter of the
	// window).
	Reserve int
	// KeepRecent is the token budget for the tail kept verbatim. Zero means
	// a quarter of the usable window, clamped to [2000, 15000].
	KeepRecent int
}

func (p *CompactPolicy) reserve() int {
	if p.Reserve > 0 {
		return p.Reserve
	}
	return min(20_000, p.ContextTokens/4)
}

func (p *CompactPolicy) keepRecent() int {
	if p.KeepRecent > 0 {
		return p.KeepRecent
	}
	usable := p.ContextTokens - p.reserve()
	return max(2_000, min(15_000, usable/4))
}

// threshold is the context estimate at which compaction fires.
func (p *CompactPolicy) threshold(maxOutput int) int {
	t := p.ContextTokens - p.reserve() - maxOutput
	if t <= 0 {
		return max(1, p.ContextTokens-p.reserve())
	}
	return t
}

// contextEstimate reads the current context size out of the last usage
// report. Providers disagree about whether cached tokens are inside the input
// count (OpenAI style) or beside it (Anthropic style); when the cache traffic
// fits inside the input count it is assumed to be a subset.
func contextEstimate(u llm.Usage) int { return u.PromptTokens() }

// estimateTokens is the deliberately crude bytes/4 heuristic. Compaction
// needs "roughly how big", not a tokenizer: the reserve absorbs the error.
func estimateTokens(m llm.Message) int {
	n := len(m.Text)
	for _, c := range m.ToolCalls {
		n += len(c.Name) + len(c.Input)
	}
	for _, r := range m.ToolResults {
		n += len(r.Content)
	}
	// Each image attachment costs roughly 1.5k tokens at full size.
	return n/4 + 4 + len(m.Attachments)*1500
}

const compactionSystem = `You are summarizing your own working session so you can continue it
with less context. Write for yourself, not for the user. Keep exact names,
IDs, URLs and values — a vague summary loses the thread. Use these sections:

## Objective
What the user is trying to get done, in their terms.

## Important Details
Facts discovered that still matter: names, IDs, configuration, constraints,
things that failed and why.

## Work State
Completed / Active / Blocked, as three short lists.

## Next Move
The single next concrete action.

If the transcript already contains an earlier summary, merge it into this one
rather than repeating it. Where the earlier summary and the newer conversation
conflict, the conversation wins.`

// compactionQuestion frames the summary as an ordinary exchange when it is
// spliced back into history.
const compactionQuestion = "Summarize the session so far, so we can continue with less context."

// maybeCompact fires the policy when the projected next request would cross
// the threshold. It is called between inferences, never mid-splice.
func (s *Session) maybeCompact(ctx context.Context, totals *UsageTotals) error {
	policy := s.setup.Compact
	if policy == nil || s.lastUsage == (llm.Usage{}) {
		return nil
	}
	if contextEstimate(s.lastUsage) < policy.threshold(s.budget.MaxOutputTokens) {
		return nil
	}
	if err := s.compact(ctx, totals); err != nil {
		if errors.Is(err, errCheckpoint) {
			return err
		}
		// Failing to compact is not fatal here: the next inference either
		// fits after all or comes back as an overflow, which has its own path.
		s.log.Warn("compaction failed", "err", err)
	}
	return nil
}

// compact summarizes everything before the retained tail and splices the
// summary back in. Completed iterations from the current turn may be folded;
// the retained boundary always leaves assistant calls paired with results.
func (s *Session) compact(ctx context.Context, totals *UsageTotals) error {
	policy := s.setup.Compact
	tailStart := s.tailStart(policy.keepRecent())
	if tailStart == 0 {
		return fmt.Errorf("harness: nothing before the current tail to compact")
	}

	s.log.Info("compacting", "messages", tailStart, "kept", len(s.history)-tailStart)
	maxTranscriptBytes := 128 << 10
	if policy.ContextTokens > 0 {
		// Keep the summarization request comfortably under the model's context
		// window so compacting after ContextOverflow does not overflow again.
		if bounded := (policy.ContextTokens - policy.reserve()) * 2; bounded > 4096 && bounded < maxTranscriptBytes {
			maxTranscriptBytes = bounded
		}
	}
	resp, err := s.infer(ctx, llm.Request{
		System: compactionSystem,
		Messages: []llm.Message{{
			Role: llm.RoleUser,
			Text: "Transcript to summarize:\n\n" + renderTranscript(s.history[:tailStart], maxTranscriptBytes),
		}},
		MaxTokens: 4096,
	}, totals)
	if err != nil {
		return fmt.Errorf("harness: summarizing for compaction: %w", err)
	}
	summary := resp.Message.Text
	if summary == "" {
		return fmt.Errorf("harness: the compaction summary came back empty")
	}
	totals.InputTokens += resp.Usage.InputTokens
	totals.OutputTokens += resp.Usage.OutputTokens
	totals.CacheRead += resp.Usage.CacheRead
	totals.CacheWrite += resp.Usage.CacheWrite
	totals.Compactions++

	tail := s.history[tailStart:]
	spliced := make([]llm.Message, 0, len(tail)+2)
	if len(tail) > 0 && tail[0].Role == llm.RoleAssistant {
		// An intra-turn cut starts at an assistant/tool-result pair. A single
		// user summary before it preserves provider alternation without inventing
		// a tool result for calls that were summarized away.
		spliced = append(spliced, llm.Message{
			Role: llm.RoleUser,
			Text: compactionQuestion + "\n\n" + summary,
		})
	} else {
		spliced = append(spliced,
			llm.Message{Role: llm.RoleUser, Text: compactionQuestion},
			llm.Message{Role: llm.RoleAssistant, Text: summary},
		)
	}
	spliced = append(spliced, tail...)
	s.history = spliced
	s.turnStart = 0
	// The context just shrank; the stale estimate must not re-trigger.
	s.lastUsage = llm.Usage{}

	s.emit(Event{
		Type: EventCompaction, Text: summary,
		Summary: fmt.Sprintf("compacted %d messages into a summary", tailStart),
	})
	if err := s.checkpoint(s.history); err != nil {
		return fmt.Errorf("%w: %w", errCheckpoint, err)
	}
	return nil
}

var errCheckpoint = errors.New("harness: checkpoint failed")

// tailStart picks a balanced boundary whose recent tail meets the budget. A
// text user message starts a normal turn. An assistant message starts a
// completed assistant/tool-result iteration; retaining both prevents orphaned
// results while allowing one long user request to compact repeatedly.
func (s *Session) tailStart(keepRecent int) int {
	best := 0
	spent := 0
	allowIntraTurn := false
	for i := s.turnStart + 1; i < len(s.history); i++ {
		if s.history[i].Role == llm.RoleAssistant {
			allowIntraTurn = true
			break
		}
	}
	for i := len(s.history) - 1; i > 0; i-- {
		spent += estimateTokens(s.history[i])
		m := s.history[i]
		boundary := (allowIntraTurn && i > s.turnStart && m.Role == llm.RoleAssistant) ||
			(m.Role == llm.RoleUser && m.Text != "" && len(m.ToolResults) == 0)
		if !boundary {
			continue
		}
		best = i
		if spent >= keepRecent {
			break
		}
	}
	return best
}

// renderTranscript flattens history for the summarizer. Tool outputs are the
// bulk of a long session and the least dense; they get clipped hardest, and
// the overall transcript is capped so summarizing never overflows the window.
func renderTranscript(history []llm.Message, maxBytes int) string {
	var b strings.Builder
	for _, m := range history {
		switch m.Role {
		case llm.RoleUser:
			if m.Text != "" {
				fmt.Fprintf(&b, "[User]: %s\n", clipTo(m.Text, 4000))
			}
			for _, r := range m.ToolResults {
				fmt.Fprintf(&b, "[Tool result]: %s\n", clipTo(r.Content, 2000))
			}
		case llm.RoleAssistant:
			if m.Text != "" {
				fmt.Fprintf(&b, "[Assistant]: %s\n", clipTo(m.Text, 4000))
			}
			for _, c := range m.ToolCalls {
				fmt.Fprintf(&b, "[Assistant tool call]: %s(%s)\n", c.Name, clipTo(string(c.Input), 500))
			}
		}
		if maxBytes > 0 && b.Len() >= maxBytes {
			return clipUTF8(b.String(), maxBytes) + "\n…(earlier transcript truncated for summarization)"
		}
	}
	return b.String()
}

func clipTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return clipUTF8(s, n) + "…(clipped)"
}
