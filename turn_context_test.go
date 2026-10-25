package harness

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// The host's TurnContext rides with the current prompt only: the model sees
// this turn's facts on every request of the turn, earlier turns' prompts are
// sent as they were, and nothing of it is stored.
func TestTurnContextRidesWithTheCurrentPromptOnly(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{
		toolTurn("call-1", "reader", `{}`),
		textTurn("first answer"),
		textTurn("second answer"),
	}}
	inventories := []string{"buckets: a, b", "buckets: a, b, Camera-Feed"}
	calls := 0
	var stored []llm.Message
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := NewSession(ctx, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor, Prompt: "test", Logger: quietLogger(),
		TurnContext: func(context.Context) string {
			calls++
			return " " + inventories[calls-1] + " "
		},
		OnTurn: func(h []llm.Message, _ StopCause, _ UsageTotals) { stored = h },
	}, DefaultBudget())
	require.NoError(t, err)
	defer sess.Close()

	for _, prompt := range []string{"what do I have?", "rename Camera-Feed"} {
		require.NoError(t, sess.Send(prompt))
		for ev := range sess.Events() {
			if ev.Type == EventDone {
				break
			}
		}
	}

	require.Equal(t, 2, calls, "consulted once per turn, not per request")
	require.Len(t, prov.seen, 3)
	turn1 := HostNoticePrefix + "buckets: a, b\n\n[The user's message follows.]\nwhat do I have?"
	require.Equal(t, turn1, prov.seen[0].Messages[0].Text)
	require.Equal(t, turn1, prov.seen[1].Messages[0].Text, "every request of the turn carries it")

	second := prov.seen[2].Messages
	require.Equal(t, "what do I have?", second[0].Text, "an earlier turn's prompt goes out as the user wrote it")
	last := second[len(second)-1]
	require.True(t, strings.HasPrefix(last.Text, HostNoticePrefix+"buckets: a, b, Camera-Feed"))
	require.True(t, strings.HasSuffix(last.Text, "rename Camera-Feed"))

	for _, m := range stored {
		require.NotContains(t, m.Text, "buckets:", "turn context is never stored")
	}
}

func TestTurnContextPanicIsContained(t *testing.T) {
	prov := &fakeProvider{turns: []*llm.Response{textTurn("ok")}}
	events := runTurn(t, Setup{
		Provider: prov, Kit: mustKit(t, reader), Grant: Advisor,
		TurnContext: func(context.Context) string { panic("inventory down") },
	}, DefaultBudget(), "hello")
	require.Equal(t, StopCauseComplete, lastEvent(events).Reason)
	require.Equal(t, "hello", prov.seen[0].Messages[0].Text)
}
