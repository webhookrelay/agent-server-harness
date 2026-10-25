package harness

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// A host finish check gets one chance per turn to send the model back to
// work: the notice lands in history, the model acts on it with tools, and
// its follow-up reply ends the turn.
func TestFinishCheckContinuesTheTurnOnce(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		textTurn("all done"),
		toolTurn("call-1", "reader", `{}`),
		textTurn("removed the temporary resource"),
	}}
	var checks int
	var gotTurn []llm.Message
	var history []llm.Message
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
		FinishCheck: func(_ context.Context, turn []llm.Message) string {
			checks++
			gotTurn = turn
			return "you created a temporary resource"
		},
		OnTurn: func(h []llm.Message, _ StopCause, _ UsageTotals) { history = h },
	}, DefaultBudget(), "do it")

	require.Equal(t, StopCauseComplete, lastEvent(events).Reason)
	require.Equal(t, 1, checks, "the check runs once per turn, not after the follow-up")
	// The check sees exactly this turn: the prompt and the reply so far.
	require.Len(t, gotTurn, 2)
	require.Equal(t, "do it", gotTurn[0].Text)
	require.Equal(t, "all done", gotTurn[1].Text)
	require.True(t, hasText(events, "all done"))
	require.True(t, hasText(events, "removed the temporary resource"))

	// user, assistant, notice, assistant(tool), tool result, assistant
	require.Len(t, history, 6)
	require.True(t, IsHostNotice(history[2]))
	require.Equal(t, HostNoticePrefix+"you created a temporary resource", history[2].Text)
	require.False(t, IsHostNotice(history[0]))
	require.Equal(t, 0, lastUserMessage(history), "a host notice is never mistaken for the user's prompt")

	require.Len(t, prov.seen, 3)
	last := prov.seen[1].Messages[len(prov.seen[1].Messages)-1]
	require.True(t, IsHostNotice(last), "the model reads the notice")
	require.NotEmpty(t, prov.seen[1].Tools, "tools stay available to act on the notice")
}

// An empty return means nothing to say: the turn ends as it would without
// a check.
func TestFinishCheckEmptyReturnEndsTheTurn(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("all done")}}
	var history []llm.Message
	runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
		FinishCheck: func(context.Context, []llm.Message) string { return "  " },
		OnTurn:      func(h []llm.Message, _ StopCause, _ UsageTotals) { history = h },
	}, DefaultBudget(), "do it")
	require.Equal(t, 1, prov.calls)
	require.Len(t, history, 2)
}

// When the model has nothing to add after the notice, the notice and the
// empty reply are dropped and the original reply stands.
func TestFinishCheckEmptyFollowUpIsDropped(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("all done"), textTurn("")}}
	var history []llm.Message
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
		FinishCheck: func(context.Context, []llm.Message) string { return "anything temporary?" },
		OnTurn:      func(h []llm.Message, _ StopCause, _ UsageTotals) { history = h },
	}, DefaultBudget(), "do it")
	require.Equal(t, StopCauseComplete, lastEvent(events).Reason)
	require.Equal(t, 2, prov.calls)
	require.Len(t, history, 2)
	require.Equal(t, "all done", history[1].Text)
}

// The final budgeted step withholds tools, so a notice there could not be
// acted on; the check is skipped rather than wasting the step.
func TestFinishCheckSkippedWhenNoToolStepRemains(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("all done")}}
	budget := DefaultBudget()
	budget.MaxIterations = 1
	var checks int
	runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
		FinishCheck: func(context.Context, []llm.Message) string { checks++; return "x" },
	}, budget, "do it")
	require.Zero(t, checks)
	require.Equal(t, 1, prov.calls)
}

func TestFinishCheckPanicIsContained(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("all done")}}
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
		FinishCheck: func(context.Context, []llm.Message) string { panic("boom") },
	}, DefaultBudget(), "do it")
	require.Equal(t, StopCauseComplete, lastEvent(events).Reason)
	require.Equal(t, 1, prov.calls)
}

func TestIsHostNoticeRequiresThePrefixOnAUserTextMessage(t *testing.T) {
	require.True(t, IsHostNotice(llm.Message{Role: llm.RoleUser, Text: HostNoticePrefix + "x"}))
	require.False(t, IsHostNotice(llm.Message{Role: llm.RoleAssistant, Text: HostNoticePrefix + "x"}))
	require.False(t, IsHostNotice(llm.Message{Role: llm.RoleUser, Text: "x " + HostNoticePrefix}))
	require.True(t, strings.HasSuffix(HostNoticePrefix, " "))
	// The final-step notice is host speech too: hosts hide it from the
	// user's transcript and resume does not treat it as the prompt.
	require.True(t, IsHostNotice(llm.Message{Role: llm.RoleUser, Text: stepLimitNotice}))
}
