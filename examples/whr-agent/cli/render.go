package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	harness "github.com/webhookrelay/agent-server-harness"
)

// The chat view is line-based ANSI on the normal screen buffer, not a
// full-screen TUI.
//
// That is a deliberate limit, not a shortcut. The console has to stay usable
// *while* the agent is working — stopping one sub-agent and letting its
// siblings carry on is the point of /stop <id> — and an alternate-screen
// viewport that owns the keyboard would take that away. Staying on the normal
// buffer also keeps a session scrollable in the terminal's own scrollback,
// greppable, and pipeable into a file with the colours dropped.

// spinnerFrames is the braille cycle; it advances on the same select the event
// loop already runs, so there is no second goroutine writing to the terminal.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const spinnerRate = 90 * time.Millisecond

// ui renders one conversation.
type ui struct {
	out   io.Writer
	color bool
	quiet bool

	frame  int
	status string
	// statusOn tracks whether the spinner currently occupies the cursor's line,
	// so anything else that prints can erase it first.
	statusOn bool

	// streaming is true once a fragment of the current assistant block has been
	// printed. The session emits the whole text again when the stream ends, and
	// printing that too would double every reply.
	streaming bool
	started   map[string]time.Time
	turnStart time.Time
}

func newUI(out io.Writer, color, quiet bool) *ui {
	return &ui{out: out, color: color, quiet: quiet, started: map[string]time.Time{}}
}

// colorEnabled decides once whether escapes are safe to emit. Piping the
// output into a file or a pager must produce clean text.
func colorEnabled(plain bool) bool {
	if plain || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return isTerminal()
}

// isTerminal is separate from colorEnabled because bracketed paste is not a
// decoration: NO_COLOR should strip the colours and still let you paste.
func isTerminal() bool {
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// Bracketed paste. With it on, the terminal wraps pasted text in these markers,
// which is the only way to tell a pasted newline from a pressed Return — and
// without that distinction a pasted payload is torn into one message and forty
// stray control commands.
const (
	pasteOn    = "\x1b[?2004h"
	pasteOff   = "\x1b[?2004l"
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

const (
	ansiReset  = "\x1b[0m"
	ansiDim    = "\x1b[2m"
	ansiBold   = "\x1b[1m"
	ansiAccent = "\x1b[38;5;39m"  // blue: the agent's own voice
	ansiTool   = "\x1b[38;5;79m"  // teal: tool activity
	ansiChild  = "\x1b[38;5;140m" // violet: a sub-agent's work
	ansiWarn   = "\x1b[38;5;179m" // amber: refusals
	ansiBad    = "\x1b[38;5;167m" // red: errors
	ansiUser   = "\x1b[38;5;114m" // green: you
)

func (u *ui) paint(code, text string) string {
	if !u.color || code == "" {
		return text
	}
	return code + text + ansiReset
}

func (u *ui) printf(format string, args ...any) {
	u.clearStatus()
	fmt.Fprintf(u.out, format, args...)
}

// setStatus names what the agent is doing now. It only records: the spinner is
// drawn by the ticker, so a status set immediately before something else prints
// never reaches the screen at all, and the line does not flicker.
func (u *ui) setStatus(text string) {
	u.status = text
	u.frame = 0
}

func (u *ui) tick() {
	u.frame++
	u.drawStatus()
}

func (u *ui) drawStatus() {
	// While prose is streaming, the cursor sits mid-line in the reply itself.
	// Redrawing the spinner there erases what has been written so far, which
	// reads as the agent's own words being chewed up: "⠴ thinking at a payload".
	if u.status == "" || !u.color || u.streaming {
		return
	}
	// The elapsed count only appears once a turn has run long enough to make
	// waiting a question, so a fast answer is not decorated with a stopwatch.
	status := u.status
	if !u.turnStart.IsZero() {
		if seconds := int(time.Since(u.turnStart).Seconds()); seconds > 2 {
			status = fmt.Sprintf("%s  %ds", status, seconds)
		}
	}
	fmt.Fprintf(u.out, "\r\x1b[K  %s %s",
		u.paint(ansiAccent, spinnerFrames[u.frame%len(spinnerFrames)]), u.paint(ansiDim, status))
	u.statusOn = true
}

func (u *ui) clearStatus() {
	if u.statusOn {
		fmt.Fprint(u.out, "\r\x1b[K")
		u.statusOn = false
	}
}

// prompt draws the input line. It is the only thing on screen the user types
// into, so it stays visually distinct from everything the agent produced.
func (u *ui) prompt(pending int) {
	u.clearStatus()
	label := ""
	if pending > 0 {
		label = u.paint(ansiDim, fmt.Sprintf("%d image(s) attached ", pending))
	}
	fmt.Fprintf(u.out, "\n%s %s", u.paint(ansiUser+ansiBold, "▌"), label)
}

func (u *ui) banner(lines []string) {
	width := 0
	for _, line := range lines {
		if n := visibleWidth(line); n > width {
			width = n
		}
	}
	fmt.Fprintf(u.out, "\n%s\n", u.paint(ansiDim, "  ╭"+strings.Repeat("─", width+2)+"╮"))
	for i, line := range lines {
		style := ansiDim
		if i == 0 {
			style = ansiAccent + ansiBold
		}
		fmt.Fprintf(u.out, "  %s %s%s %s\n",
			u.paint(ansiDim, "│"), u.paint(style, line),
			strings.Repeat(" ", width-visibleWidth(line)), u.paint(ansiDim, "│"))
	}
	fmt.Fprintf(u.out, "%s\n", u.paint(ansiDim, "  ╰"+strings.Repeat("─", width+2)+"╯"))
}

// visibleWidth counts runes, ignoring escapes. The banner is built from plain
// strings, so this only has to be right about multi-byte characters.
func visibleWidth(s string) int { return len([]rune(s)) }

// event renders one event and reports whether the turn ended.
func (u *ui) event(ev harness.Event) bool {
	indent, tag := "  ", ""
	if ev.Child != "" {
		indent, tag = "      ", u.paint(ansiChild, ev.Child)+" "
	}

	switch ev.Type {
	case harness.EventTextDelta:
		if !u.streaming {
			u.clearStatus()
			fmt.Fprintf(u.out, "\n%s", indent)
			u.streaming = true
		}
		// Terminals wrap long lines themselves; only explicit newlines need the
		// indent re-applied, so streamed prose stays aligned without buffering
		// it first and losing the point of streaming.
		fmt.Fprint(u.out, strings.ReplaceAll(ev.Text, "\n", "\n"+indent))

	case harness.EventText:
		if u.streaming {
			// Already shown fragment by fragment.
			fmt.Fprintln(u.out)
			u.streaming = false
			u.setStatus("thinking")
			return false
		}
		u.printf("\n%s%s%s\n", indent, tag, strings.ReplaceAll(ev.Text, "\n", "\n"+indent))
		u.setStatus("thinking")

	case harness.EventChildStart:
		u.printf("  %s %s %s   %s\n",
			u.paint(ansiChild, "⇣"), u.paint(ansiChild, ev.Child),
			ev.Text, u.paint(ansiDim, "/stop "+ev.Child))

	case harness.EventChildDone:
		u.printf("  %s %s %s%s\n",
			u.paint(ansiChild, "⇡"), u.paint(ansiChild, ev.Child),
			ev.Reason, u.paint(ansiDim, spend(ev.Usage)))

	case harness.EventToolCall:
		u.started[ev.CallID] = ev.At
		u.setStatus(strings.TrimSpace(tagPlain(ev.Child) + ev.Tool))
		if !u.quiet {
			u.printf("%s%s %s%s\n", indent, u.paint(ansiTool, "●"), tag, u.paint(ansiBold, ev.Tool))
		}

	case harness.EventToolResult:
		if !u.quiet {
			glyph, style := "└", ansiDim
			if ev.IsError {
				glyph, style = "└", ansiBad
			}
			u.printf("%s%s %s%s\n", indent, u.paint(ansiDim, glyph),
				u.paint(style, ev.Summary), u.paint(ansiDim, u.took(ev)))
		}
		u.setStatus("thinking")

	case harness.EventRefused:
		u.printf("%s%s %s%s %s\n", indent, u.paint(ansiWarn, "⊘"), tag,
			u.paint(ansiWarn, ev.Tool), u.paint(ansiDim, "refused — needs "+ev.Needs))

	case harness.EventError:
		u.printf("\n%s%s %s%s\n", indent, u.paint(ansiBad, "!!"), tag, u.paint(ansiBad, ev.Text))

	case harness.EventDone:
		u.status = ""
		u.streaming = false
		u.clearStatus()
		if !u.quiet && ev.Usage != nil {
			fmt.Fprintf(u.out, "\n  %s\n", u.paint(ansiDim, fmt.Sprintf(
				"%s · %d steps · %d tool calls%s", ev.Reason,
				ev.Usage.Iterations, ev.Usage.ToolCalls, spend(ev.Usage))))
		}
		return true
	}
	return false
}

// took reports how long a tool call ran, from the pair of events rather than a
// field, because a result may arrive long after its call on a busy turn.
func (u *ui) took(ev harness.Event) string {
	start, ok := u.started[ev.CallID]
	if !ok || ev.At.IsZero() {
		return ""
	}
	delete(u.started, ev.CallID)
	if elapsed := ev.At.Sub(start); elapsed >= 200*time.Millisecond {
		return fmt.Sprintf("  %.1fs", elapsed.Seconds())
	}
	return ""
}

func tagPlain(child string) string {
	if child == "" {
		return ""
	}
	return child + " "
}

// spend renders tokens with the cache hit rate, which is the number worth
// watching: a turn that misses the cache costs several times one that hits it.
//
// The prompt total comes from UsageTotals rather than being added up here. The
// two providers disagree about whether InputTokens already includes the cached
// tokens, and adding them anyway reported a session running at 96% as 49%.
func spend(usage *harness.UsageTotals) string {
	if usage == nil {
		return ""
	}
	line := fmt.Sprintf(" · %s in / %s out", count(usage.PromptTokens()), count(usage.OutputTokens))
	if usage.CacheRead+usage.CacheWrite > 0 {
		line += fmt.Sprintf(" · %.0f%% cached", 100*usage.CacheHitRate())
	}
	return line
}

func count(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	return fmt.Sprintf("%.1fk", float64(n)/1000)
}

// consoleWriter is the seam that keeps one thing in charge of the terminal.
//
// slog writes to stderr while the renderer writes to stdout, and on a terminal
// those are the same screen. The renderer leaves a spinner on the current line
// between events, so a log record written straight to stderr lands in the
// middle of it and neither is readable. Everything the logger emits goes
// through here instead, which erases that line first.
type consoleWriter struct {
	mu  sync.Mutex
	out io.Writer
	ui  *ui
}

func newConsoleWriter(out io.Writer) *consoleWriter { return &consoleWriter{out: out} }

// attach hands the writer the renderer to co-ordinate with. Before a chat
// starts there is no spinner to erase, so an unattached writer is just stderr.
func (w *consoleWriter) attach(u *ui) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ui = u
}

func (w *consoleWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ui != nil {
		w.ui.clearStatus()
	}
	return w.out.Write(p)
}
