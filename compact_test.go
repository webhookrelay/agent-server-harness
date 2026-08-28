package harness

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// seqProvider plays a fixed sequence of results, responses or errors, and
// records every request — compaction is judged by what the model was sent.
type seqProvider struct {
	mu    sync.Mutex
	steps []func() (*llm.Response, error)
	seen  []llm.Request
}

func (p *seqProvider) Name() string { return "seq" }

func (p *seqProvider) Infer(_ context.Context, req llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, req)
	if len(p.steps) == 0 {
		return nil, errors.New("seq exhausted")
	}
	step := p.steps[0]
	p.steps = p.steps[1:]
	return step()
}

func respond(text string, input int) func() (*llm.Response, error) {
	return func() (*llm.Response, error) {
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, Text: text},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: input, OutputTokens: 10},
		}, nil
	}
}

func failWith(err error) func() (*llm.Response, error) {
	return func() (*llm.Response, error) { return nil, err }
}

func respondTool(id, raw string, input int) func() (*llm.Response, error) {
	return func() (*llm.Response, error) {
		resp := toolTurn(id, "reader", raw)
		resp.Usage = llm.Usage{InputTokens: input, OutputTokens: 10}
		return resp, nil
	}
}

// compactSession drives a session through several turns against a policy.
func compactSession(t *testing.T, prov llm.Provider, policy *CompactPolicy, turns ...string) [][]Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := NewSession(ctx, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
		Prompt: "test agent", Logger: quietLogger(),
		Compact: policy, Retries: 1,
	}, Budget{MaxOutputTokens: 50})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	var all [][]Event
	for _, msg := range turns {
		if err := sess.Send(msg); err != nil {
			t.Fatal(err)
		}
		var events []Event
		for ev := range sess.Events() {
			events = append(events, ev)
			if ev.Type == EventDone {
				break
			}
		}
		all = append(all, events)
	}
	return all
}

// The core recipe: when the context estimate crosses the threshold, older
// turns are summarized and spliced back as an ordinary exchange, and the
// current turn survives verbatim.
func TestCompactionSplicesASummaryBeforeTheCurrentTurn(t *testing.T) {
	prov := &seqProvider{steps: []func() (*llm.Response, error){
		respond("first answer", 900),                       // pushes the estimate over the threshold
		respond("SUMMARY: we set up the first thing", 100), // the summarizer call
		respond("second answer", 120),
	}}
	// threshold = 1000 - 100 (reserve) - 50 (max output) = 850 < 900.
	policy := &CompactPolicy{ContextTokens: 1000, Reserve: 100, KeepRecent: 10}

	turns := compactSession(t, prov, policy, "first question", "second question")

	var compacted *Event
	for i, ev := range turns[1] {
		if ev.Type == EventCompaction {
			compacted = &turns[1][i]
		}
	}
	if compacted == nil {
		t.Fatal("no compaction happened despite the estimate crossing the threshold")
	}
	if !strings.Contains(compacted.Text, "SUMMARY") {
		t.Fatalf("the compaction event does not carry the summary: %q", compacted.Text)
	}

	// The summarizer call got the transcript, not the conversation.
	if len(prov.seen) != 3 {
		t.Fatalf("expected 3 provider calls, got %d", len(prov.seen))
	}
	if !strings.Contains(prov.seen[1].System, "summarizing") {
		t.Fatalf("the second call was not the summarizer: %q", prov.seen[1].System)
	}
	if !strings.Contains(prov.seen[1].Messages[0].Text, "first question") {
		t.Fatal("the transcript is missing the compacted turn")
	}

	// The conversation the model then saw: summary exchange + current turn.
	msgs := prov.seen[2].Messages
	if len(msgs) != 3 {
		t.Fatalf("spliced history should be 3 messages, got %d", len(msgs))
	}
	if msgs[0].Text != compactionQuestion || !strings.Contains(msgs[1].Text, "SUMMARY") {
		t.Fatalf("the splice is not an ordinary exchange: %+v", msgs[:2])
	}
	if msgs[2].Text != "second question" {
		t.Fatalf("the current turn did not survive verbatim: %q", msgs[2].Text)
	}

	done := turns[1][len(turns[1])-1]
	if done.Reason != StopCauseComplete {
		t.Fatalf("the compacted turn did not complete: %s", done.Reason)
	}
	if done.Usage.Compactions != 1 {
		t.Fatalf("compaction was not counted: %+v", done.Usage)
	}
}

// A provider-reported overflow is recovered by compacting once; the retried
// request must be the compacted one.
func TestOverflowIsRecoveredByCompactionOnce(t *testing.T) {
	prov := &seqProvider{steps: []func() (*llm.Response, error){
		respond("first answer", 100), // well under the threshold
		failWith(llm.ContextOverflow(errors.New("prompt is too long"))),
		respond("SUMMARY: earlier work", 80),
		respond("recovered answer", 90),
	}}
	policy := &CompactPolicy{ContextTokens: 100_000, KeepRecent: 10}

	turns := compactSession(t, prov, policy, "first question", "second question")

	done := turns[1][len(turns[1])-1]
	if done.Reason != StopCauseComplete {
		t.Fatalf("overflow was not recovered: %s", done.Reason)
	}
	// Call 4 is the retried conversation, now compacted.
	last := prov.seen[3].Messages
	if last[0].Text != compactionQuestion {
		t.Fatalf("the retried request was not compacted: %+v", last[0])
	}
}

// A second overflow means the conversation cannot be made to fit. The turn
// must stop with the overflow cause, not loop compact-overflow forever.
func TestASecondOverflowStopsHonestly(t *testing.T) {
	overflow := llm.ContextOverflow(errors.New("prompt is too long"))
	prov := &seqProvider{steps: []func() (*llm.Response, error){
		respond("first answer", 100),
		failWith(overflow),
		respond("SUMMARY: earlier work", 80),
		failWith(overflow), // still too big after compaction
	}}
	policy := &CompactPolicy{ContextTokens: 100_000, KeepRecent: 10}

	turns := compactSession(t, prov, policy, "first question", "second question")

	done := turns[1][len(turns[1])-1]
	if done.Reason != StopCauseOverflow {
		t.Fatalf("a second overflow should stop with context_overflow, got %s", done.Reason)
	}
	if len(prov.seen) != 4 {
		t.Fatalf("the loop kept going after the second overflow: %d calls", len(prov.seen))
	}
}

// Without a policy the old behaviour holds: overflow is an honest stop.
func TestOverflowWithoutAPolicyStops(t *testing.T) {
	prov := &seqProvider{steps: []func() (*llm.Response, error){
		failWith(llm.ContextOverflow(errors.New("prompt is too long"))),
	}}
	turns := compactSession(t, prov, nil, "question")
	done := turns[0][len(turns[0])-1]
	if done.Reason != StopCauseOverflow {
		t.Fatalf("expected context_overflow, got %s", done.Reason)
	}
}

// A single user request can contain many assistant/tool-result iterations.
// Compaction must cut a completed prefix inside that turn rather than waiting
// for another user message that may never arrive.
func TestCompactionCutsABalancedPrefixInsideOneLongTurn(t *testing.T) {
	prov := &seqProvider{steps: []func() (*llm.Response, error){
		respondTool("first", `{"page":1}`, 100),
		respondTool("second", `{"page":2}`, 900),
		respond("SUMMARY: objective and first page are complete", 80),
		respond("finished after compaction", 120),
	}}
	policy := &CompactPolicy{ContextTokens: 1000, Reserve: 100, KeepRecent: 10}

	turns := compactSession(t, prov, policy, "inspect every page")
	done := turns[0][len(turns[0])-1]
	if done.Reason != StopCauseComplete || done.Usage.Compactions != 1 {
		t.Fatalf("long turn did not compact and finish: %+v", done)
	}
	if len(prov.seen) != 4 {
		t.Fatalf("expected two tools, a summary, and final inference; got %d", len(prov.seen))
	}
	last := prov.seen[3].Messages
	if len(last) < 3 || !strings.Contains(last[0].Text, "SUMMARY") {
		t.Fatalf("intra-turn summary was not installed: %+v", last)
	}
	if last[1].Role != llm.RoleAssistant || len(last[1].ToolCalls) != 1 ||
		last[2].Role != llm.RoleUser || len(last[2].ToolResults) != 1 {
		t.Fatalf("retained tool call/result pair is unbalanced: %+v", last)
	}
}
