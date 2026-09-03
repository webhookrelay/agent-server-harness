package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
)

// The session emits the whole assistant text again once streaming ends. A
// renderer that shows both prints every reply twice.
func TestStreamedProseIsNotPrintedTwice(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, false, false)

	u.event(harness.Event{Type: harness.EventTextDelta, Text: "You have ", Iteration: 1})
	u.event(harness.Event{Type: harness.EventTextDelta, Text: "three buckets.", Iteration: 1})
	u.event(harness.Event{Type: harness.EventText, Text: "You have three buckets.", Iteration: 1})

	require.Equal(t, 1, strings.Count(buf.String(), "You have three buckets."))
}

// Without a stream — a provider that does not support it, or a turn that only
// called tools — the completed text is the only chance to show the reply.
func TestUnstreamedProseIsPrinted(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, false, false)
	u.event(harness.Event{Type: harness.EventText, Text: "All three are healthy.", Iteration: 1})
	require.Contains(t, buf.String(), "All three are healthy.")
}

// Piping the transcript into a file or a pager must produce clean text, so no
// escape may be emitted when colour is off.
func TestNoEscapesWhenColourIsOff(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, false, false)
	for _, ev := range demoEvents() {
		u.event(ev)
	}
	u.banner([]string{"◆ Webhook Relay agent", "assistant · 27 tools"})
	u.prompt(2)
	require.NotContains(t, buf.String(), "\x1b")
}

// A child's work must be visibly a child's, or a host reading the transcript
// attributes a sub-agent's tool calls to the agent it is talking to.
func TestChildWorkIsLabelledAndIndented(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, false, false)
	u.event(harness.Event{Type: harness.EventToolCall, Tool: "web_read", Child: "child-1", CallID: "c1"})

	line := lineContaining(t, buf.String(), "web_read")
	require.True(t, strings.HasPrefix(line, "      "), "a child's tool call was not indented: %q", line)
	require.Contains(t, line, "child-1")
}

func TestParentWorkCarriesNoChildLabel(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, false, false)
	u.event(harness.Event{Type: harness.EventToolCall, Tool: "relay_buckets", CallID: "c1"})

	line := lineContaining(t, buf.String(), "relay_buckets")
	require.False(t, strings.HasPrefix(line, "      "))
	require.NotContains(t, line, "child-")
}

func TestRefusalNamesTheMissingPermission(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, false, false)
	u.event(harness.Event{Type: harness.EventRefused, Tool: "relay_delete_bucket", Needs: "routing:drop"})
	require.Contains(t, buf.String(), "routing:drop")
}

// EventDone ends the turn and nothing else does; a renderer that returns early
// on a child's completion stops mid-conversation.
func TestOnlyEventDoneEndsTheTurn(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, false, false)
	require.False(t, u.event(harness.Event{Type: harness.EventChildDone, Child: "child-1"}))
	require.True(t, u.event(harness.Event{
		Type: harness.EventDone, Reason: harness.StopCauseComplete,
		Usage: &harness.UsageTotals{Iterations: 3, ToolCalls: 2, InputTokens: 12400, CacheRead: 11000},
	}))
	require.Contains(t, buf.String(), "12.4k in")
	require.Contains(t, buf.String(), "cached")
}

// Rendered with colour so it can be eyeballed: go test ./... -run Demo -v
func TestDemoTranscript(t *testing.T) {
	if !testing.Verbose() {
		t.Skip("run with -v to see the rendered transcript")
	}
	u := newUI(os.Stdout, true, false)
	u.banner([]string{
		"◆ Webhook Relay agent",
		"openai-compat/qwen3.8-flash-next · assistant · 27 tools · 0 playbooks",
		"4f2a91c8 · relay.db",
		"/help for commands · Ctrl-D to leave",
	})
	u.prompt(0)
	u.printf("why did stripe stop reaching my server?\n")
	u.turnStart = time.Now()
	u.setStatus("thinking")
	for _, ev := range demoEvents() {
		u.event(ev)
	}
	u.prompt(0)
	u.printf("\n")
}

func demoEvents() []harness.Event {
	now := time.Now()
	return []harness.Event{
		{Type: harness.EventToolCall, Tool: "relay_buckets", CallID: "c1", At: now},
		{Type: harness.EventToolResult, Tool: "relay_buckets", CallID: "c1",
			Summary: "3 buckets", At: now.Add(410 * time.Millisecond)},
		{Type: harness.EventToolCall, Tool: "relay_delivery_log", CallID: "c2", At: now},
		{Type: harness.EventToolResult, Tool: "relay_delivery_log", CallID: "c2",
			Summary: "4 of 128 deliveries", At: now.Add(900 * time.Millisecond)},
		{Type: harness.EventChildStart, Child: "child-1", Text: "read Stripe's signature docs"},
		{Type: harness.EventToolCall, Tool: "web_read", Child: "child-1", CallID: "c3", At: now},
		{Type: harness.EventToolResult, Tool: "web_read", Child: "child-1", CallID: "c3",
			Summary: "read stripe.com/docs/webhooks", At: now.Add(1200 * time.Millisecond)},
		{Type: harness.EventChildDone, Child: "child-1", Reason: harness.StopCauseComplete,
			Usage: &harness.UsageTotals{InputTokens: 8200, OutputTokens: 240, CacheRead: 7600}},
		{Type: harness.EventToolCall, Tool: "relay_delivery", CallID: "c4", At: now},
		{Type: harness.EventToolResult, Tool: "relay_delivery", CallID: "c4", IsError: true,
			Summary: "delivery 9f2 failed: 401", At: now.Add(300 * time.Millisecond)},
		{Type: harness.EventRefused, Tool: "relay_delete_output", Needs: "routing:drop"},
		{Type: harness.EventText, Iteration: 4, Text: "Stripe is reaching you — your server is rejecting it.\n" +
			"All four failures are 401s, and the signature header never arrives\n" +
			"because the function on the input rewrites the body without it."},
		{Type: harness.EventDone, Reason: harness.StopCauseComplete,
			Usage: &harness.UsageTotals{Iterations: 4, ToolCalls: 4, InputTokens: 24100,
				OutputTokens: 890, CacheRead: 21400}},
	}
}

func lineContaining(t *testing.T, out, needle string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	t.Fatalf("no line containing %q in:\n%s", needle, out)
	return ""
}

// slog writes to stderr and the renderer to stdout, which on a terminal are
// the same screen. A log record written while the spinner is parked on the
// current line produced "⠼ thinkingtime=2026-09-01T16:21:18 level=ERROR …".
func TestLogOutputErasesTheSpinnerBeforeWriting(t *testing.T) {
	var terminal bytes.Buffer
	u := newUI(&terminal, true, false)
	console := newConsoleWriter(&terminal)
	console.attach(u)

	u.setStatus("thinking")
	u.tick()
	require.Contains(t, terminal.String(), "thinking")

	_, err := console.Write([]byte("level=ERROR msg=\"inference failed\"\n"))
	require.NoError(t, err)

	// \r\x1b[K is the erase; it must come between the spinner and the record.
	spinner := strings.Index(terminal.String(), "thinking")
	erase := strings.LastIndex(terminal.String(), "\r\x1b[K")
	record := strings.Index(terminal.String(), "level=ERROR")
	require.Less(t, spinner, erase)
	require.Less(t, erase, record)
}

// Before a chat starts there is no renderer to co-ordinate with, and the
// writer must still behave as plain stderr.
func TestConsoleWriterIsPlainStderrUntilAttached(t *testing.T) {
	var buf bytes.Buffer
	_, err := newConsoleWriter(&buf).Write([]byte("wiring failed\n"))
	require.NoError(t, err)
	require.Equal(t, "wiring failed\n", buf.String())
}

// Pasting a multi-line payload used to send the first line as the message and
// deliver the rest to the in-turn control handler, one "the agent is working"
// per line, with the payload itself never reaching the agent.
func TestABracketedPasteArrivesAsOneMessage(t *testing.T) {
	payload := "{\n  \"id\": 42,\n  \"items\": [1, 2, 3]\n}"
	got := feed(t, pasteStart+payload+pasteEnd+"\n")
	require.Equal(t, []string{payload}, got)
}

// Text typed before a paste is part of the same message, not a separate one.
func TestTypingBeforeAPasteStaysOneMessage(t *testing.T) {
	got := feed(t, "turn this into a slack message: "+pasteStart+"{\n  \"a\": 1\n}"+pasteEnd+"\n")
	require.Equal(t, []string{"turn this into a slack message: {\n  \"a\": 1\n}"}, got)
}

func TestASingleLinePasteIsNotSplit(t *testing.T) {
	got := feed(t, pasteStart+`{"id":42}`+pasteEnd+"\n")
	require.Equal(t, []string{`{"id":42}`}, got)
}

// Typed lines are unaffected: without markers, one line is one message.
func TestTypedLinesAreUnchanged(t *testing.T) {
	require.Equal(t, []string{"how many buckets?", "/children", "/quit"},
		feed(t, "how many buckets?\n/children\n/quit\n"))
}

// Ctrl-D in the middle of a paste must send what arrived rather than drop it.
func TestAnUnterminatedPasteIsStillDelivered(t *testing.T) {
	require.Equal(t, []string{"line one\nline two"}, feed(t, pasteStart+"line one\nline two\n"))
}

// The spinner sits on the cursor's line. While prose streams, that line is the
// reply being written, and redrawing there ate the agent's own words.
func TestTheSpinnerDoesNotOverwriteStreamingProse(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, true, false)
	u.setStatus("thinking")

	u.event(harness.Event{Type: harness.EventTextDelta, Text: "You have three ", Iteration: 1})
	u.tick()
	u.tick()
	u.event(harness.Event{Type: harness.EventTextDelta, Text: "buckets.", Iteration: 1})

	require.Contains(t, buf.String(), "You have three buckets.")
	// \r\x1b[K after the first fragment would have erased it.
	first := strings.Index(buf.String(), "You have three ")
	require.NotContains(t, buf.String()[first:], "\r\x1b[K")
}

// Once the reply is finished the spinner is welcome back.
func TestTheSpinnerReturnsAfterStreamingEnds(t *testing.T) {
	var buf bytes.Buffer
	u := newUI(&buf, true, false)
	u.event(harness.Event{Type: harness.EventTextDelta, Text: "done", Iteration: 1})
	u.event(harness.Event{Type: harness.EventText, Text: "done", Iteration: 1})
	buf.Reset()
	u.tick()
	require.Contains(t, buf.String(), "thinking")
}

// feed runs stdin through readLines and collects every message it produced.
func feed(t *testing.T, input string) []string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, os.WriteFile(file, []byte(input), 0o600))
	handle, err := os.Open(file)
	require.NoError(t, err)
	defer handle.Close()

	var got []string
	for line := range readLines(handle) {
		got = append(got, line)
	}
	return got
}
