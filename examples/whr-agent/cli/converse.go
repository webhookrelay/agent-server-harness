package cli

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	harness "github.com/webhookrelay/agent-server-harness"
	whragent "github.com/webhookrelay/agent-server-harness/examples/whr-agent"
	"github.com/webhookrelay/agent-server-harness/llm"
)

func runAsk(argv []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	var o options
	o.bind(fs)
	quiet := fs.Bool("quiet", false, "print only the agent's prose, no tool activity")
	plain := fs.Bool("plain", false, "no colour or spinner, even on a terminal")
	var images imageFlag
	fs.Var(&images, "image", "attach an image file; repeat for more than one")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: relayagent ask [flags] <prompt>\n\n"+
			"Answers one prompt and exits. With no prompt argument, reads it from stdin.\n"+
			"Use -image to send a screenshot alongside the question. With -db the turn\n"+
			"joins a stored conversation, so a later -resume continues from it.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}

	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if prompt == "" {
		stdin, err := readAll(os.Stdin)
		if err != nil {
			return err
		}
		prompt = stdin
	}
	if prompt == "" {
		fs.Usage()
		return fmt.Errorf("no prompt given")
	}

	a, err := o.build()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	conv, err := a.Start(ctx, a.sessionID)
	if err != nil {
		return err
	}
	defer conv.Close()

	u := newUI(os.Stdout, colorEnabled(*plain), *quiet)
	a.console.attach(u)
	if conv.Resumed && !*quiet {
		fmt.Fprintf(os.Stderr, "resuming %s (%d messages)\n", conv.ID, conv.Restored)
	}

	if err := conv.SendWith(prompt, images...); err != nil {
		return err
	}
	_, err = stream(u, conv.Session, nil)
	if a.store != nil && !*quiet {
		fmt.Fprintf(os.Stderr, "\n[conversation %s — resume with: relayagent chat -db %s -session %s]\n",
			conv.ID, a.options.db, conv.ID)
	}
	return err
}

// imageFlag collects -image occurrences, reading and typing each file as it is
// parsed so a bad path fails before a model is called.
type imageFlag []llm.Attachment

func (f *imageFlag) String() string { return fmt.Sprintf("%d image(s)", len(*f)) }

func (f *imageFlag) Set(path string) error {
	attachment, err := readImage(path)
	if err != nil {
		return err
	}
	*f = append(*f, attachment)
	return nil
}

// readImage sniffs the media type from the content rather than trusting the
// extension: a mislabelled file would otherwise be rejected by the provider
// after the turn had already been admitted.
func readImage(path string) (llm.Attachment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return llm.Attachment{}, err
	}
	mediaType, _, _ := strings.Cut(http.DetectContentType(data), ";")
	attachment := llm.Attachment{
		MediaType: mediaType, Data: data, Name: filepath.Base(path),
	}
	if err := attachment.Validate(); err != nil {
		return llm.Attachment{}, err
	}
	return attachment, nil
}

func runChat(argv []string) error {
	fs := flag.NewFlagSet("chat", flag.ExitOnError)
	var o options
	o.bind(fs)
	quiet := fs.Bool("quiet", false, "print only the agent's prose, no tool activity")
	plain := fs.Bool("plain", false, "no colour or spinner, even on a terminal")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: relayagent chat [flags]\n\n"+
			"Talks to the agent, one message per line. Ctrl-D or /quit to leave.\n"+
			"When a request is refused, you are offered the exact permission it needed.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}

	a, err := o.build()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	conv, err := a.Start(ctx, a.sessionID)
	if err != nil {
		return err
	}
	defer conv.Close()
	session := conv.Session

	u := newUI(os.Stdout, colorEnabled(*plain), *quiet)
	a.console.attach(u)
	u.banner(chatBanner(a, conv))

	// One reader owns stdin, because the console has to stay usable *during* a	// Ask the terminal to mark pastes, so a multi-line payload is one message.
	if isTerminal() {
		fmt.Print(pasteOn)
		defer fmt.Print(pasteOff)
	}

	// One reader owns stdin, because the console has to stay usable *during* a
	// turn: stopping a sub-agent is worthless if you can only type between them.
	lines := readLines(os.Stdin)
	var pending []llm.Attachment

	for {
		u.prompt(len(pending))
		var line string
		var ok bool
		select {
		case line, ok = <-lines:
		case <-ctx.Done():
			// Ctrl-C while waiting for input: leave through the defers, so the
			// terminal does not keep bracketed paste enabled after we exit.
			fmt.Println()
			return nil
		}
		if !ok {
			fmt.Println()
			return nil
		}
		line = strings.TrimSpace(line)
		switch {
		case line == "":
			continue
		case line == "/quit", line == "/exit":
			return nil
		case line == "/help", line == "?":
			u.printf("%s\n", u.paint(ansiDim, chatHelp))
			continue
		case line == "/grant":
			u.printf("  %s\n", a.Grant())
			continue
		case line == "/session":
			u.printf("  %s\n", conv.ID)
			continue
		case line == "/tools":
			u.printf("  %s\n", u.paint(ansiDim, strings.Join(toolNames(a), ", ")))
			continue
		case line == "/children":
			printChildren(u, session)
			continue
		case strings.HasPrefix(line, "/attach "):
			image, err := readImage(strings.TrimSpace(strings.TrimPrefix(line, "/attach ")))
			if err != nil {
				u.printf("  %s\n", u.paint(ansiBad, "could not attach: "+err.Error()))
				continue
			}
			pending = append(pending, image)
			u.printf("  %s\n", u.paint(ansiDim, fmt.Sprintf(
				"attached %s (%s, %d bytes) — it goes with your next message",
				image.Name, image.MediaType, len(image.Data))))
			continue
		}

		if err := session.SendWith(line, pending...); err != nil {
			// The attachments are kept on failure so a rejected message can be
			// retried with different words rather than re-attached from scratch.
			return err
		}
		pending = nil
		refusals, err := stream(u, session, lines)
		if err != nil {
			return err
		}
		offerElevation(u, session, refusals, lines)
	}
}

const chatHelp = `  /help            this list
  /tools           what the agent can reach right now
  /grant           what this session is permitted to do
  /session         the conversation id, for -session on a later run
  /attach <path>   queue an image for your next message
                   (paste a multi-line payload directly — it stays one message)
  /children        sub-agents running right now
  /stop <child>    stop one sub-agent; the agent decides what to do next
  /stop            end the current turn
  /quit            leave`

// chatBanner is the header: who is answering, with what, under which
// permission, and how to get back to this conversation later.
func chatBanner(a *host, conv *whragent.Conversation) []string {
	lines := []string{
		"◆ Webhook Relay agent",
		fmt.Sprintf("%s · %s · %d tools · %d playbooks",
			a.Model(), a.Grant().Label(), len(a.Kit().Available(a.Grant())), a.Playbooks().Len()),
	}
	switch {
	case a.store == nil:
		lines = append(lines, "in memory only — -db makes this survive a restart")
	case conv.Resumed:
		lines = append(lines, fmt.Sprintf("resumed %s · %d messages · %s",
			conv.ID, conv.Restored, a.options.db))
	default:
		lines = append(lines, fmt.Sprintf("%s · %s", conv.ID, a.options.db))
	}
	if entries := conv.Workspace.List(); len(entries) > 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Path)
		}
		lines = append(lines, "workspace: "+strings.Join(names, ", "))
	}
	return append(lines, "/help for commands · Ctrl-D to leave")
}

func toolNames(a *host) []string {
	tools := a.Kit().Available(a.Grant())
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

// readLines turns stdin into a channel so the event loop can select on both it
// and the session's events. A bracketed paste arrives as one message however
// many newlines it contains: the terminal marks where it began and ended, and
// everything between is what the human meant to send, not a sequence of
// separate lines to act on one at a time.
func readLines(from *os.File) <-chan string {
	lines := make(chan string)
	go func() {
		defer close(lines)
		in := bufio.NewScanner(from)
		// A pasted payload can be one very long line of minified JSON.
		in.Buffer(make([]byte, 0, 64<<10), 8<<20)

		var pasted []string
		pasting := false

		for in.Scan() {
			text := in.Text()

			if pasting {
				if end := strings.Index(text, pasteEnd); end >= 0 {
					lines <- strings.Join(append(pasted, text[:end]), "\n")
					pasted, pasting = nil, false
					continue
				}
				pasted = append(pasted, text)
				continue
			}

			start := strings.Index(text, pasteStart)
			if start < 0 {
				lines <- text
				continue
			}
			// Whatever was typed before the paste belongs to the same message.
			head, rest := text[:start], text[start+len(pasteStart):]
			if end := strings.Index(rest, pasteEnd); end >= 0 {
				lines <- head + rest[:end] + rest[end+len(pasteEnd):]
				continue
			}
			pasted, pasting = []string{head + rest}, true
		}

		// stdin closed mid-paste: send what arrived rather than dropping it.
		if len(pasted) > 0 {
			lines <- strings.Join(pasted, "\n")
		}
	}()
	return lines
}

// stream renders a turn and returns whatever the session was refused, so the
// caller can offer to allow it. Lines typed while the turn runs are control
// commands, not conversation — that is the only way to stop one sub-agent
// while its siblings carry on. The spinner advances on this same select, so
// nothing else writes to the terminal concurrently.
func stream(u *ui, session *harness.Session, lines <-chan string) ([]harness.Event, error) {
	var refusals []harness.Event
	u.turnStart = time.Now()
	u.setStatus("thinking")

	ticker := time.NewTicker(spinnerRate)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			u.tick()
		case line, ok := <-lines:
			if !ok {
				// stdin closed; keep rendering the turn to its end.
				lines = nil
				continue
			}
			control(u, session, line)
		case event, ok := <-session.Events():
			if !ok {
				return refusals, nil
			}
			if event.Type == harness.EventRefused {
				refusals = append(refusals, event)
			}
			if u.event(event) {
				return refusals, nil
			}
		}
	}
}

// control handles a line typed while the agent is working.
func control(u *ui, session *harness.Session, line string) {
	line = strings.TrimSpace(line)
	switch {
	case line == "":
	case line == "/children":
		printChildren(u, session)
	case line == "/stop":
		if err := session.CancelTurn(); err != nil {
			u.printf("  %s\n", u.paint(ansiDim, err.Error()))
		}
	case strings.HasPrefix(line, "/stop "):
		id := strings.TrimSpace(strings.TrimPrefix(line, "/stop "))
		if err := session.CancelChild(id); err != nil {
			u.printf("  %s\n", u.paint(ansiDim, err.Error()))
			return
		}
		// The stop is a request: the agent still decides what to do with the
		// partial evidence, so say that rather than claiming it is dead.
		u.printf("  %s %s\n", u.paint(ansiWarn, "⏹"),
			u.paint(ansiDim, "asked "+id+" to stop; the agent will work with what it returned"))
	default:
		u.printf("  %s\n", u.paint(ansiDim, "the agent is working — /stop <child>, /stop, or /children"))
	}
}

func printChildren(u *ui, session *harness.Session) {
	children := session.Children()
	if len(children) == 0 {
		u.printf("  %s\n", u.paint(ansiDim, "no sub-agents running"))
		return
	}
	for _, child := range children {
		state := "working"
		if child.Stopping {
			state = "stopping"
		}
		u.printf("  %s %s %s\n      %s\n      %s\n",
			u.paint(ansiChild, child.ID), u.paint(ansiDim, "["+state+"]"),
			u.paint(ansiBold, child.Tool),
			u.paint(ansiDim, "task: "+child.Task),
			u.paint(ansiDim, "now:  "+child.Activity))
	}
}

// offerElevation asks whether to widen the session's grant by exactly what was
// refused. This is the approval loop a product would render as a button: the
// refusal already names the missing access, so the question can be specific
// rather than "let the agent do more?".
func offerElevation(u *ui, session *harness.Session, refusals []harness.Event, lines <-chan string) {
	asked := map[string]bool{}
	for _, refusal := range refusals {
		if refusal.Needs == "" || asked[refusal.Needs] {
			continue
		}
		asked[refusal.Needs] = true

		scope, err := parseScope(refusal.Needs)
		if err != nil {
			continue
		}
		u.printf("\n  %s %s ", u.paint(ansiWarn, "?"),
			u.paint(ansiBold, "allow "+refusal.Needs+" for the rest of this conversation? [y/N]"))
		answer, ok := <-lines
		if !ok {
			return
		}
		if strings.EqualFold(strings.TrimSpace(answer), "y") {
			if err := session.Widen(scope); err != nil {
				u.printf("  %s\n", u.paint(ansiBad, "could not widen: "+err.Error()))
				continue
			}
			u.printf("  %s\n", u.paint(ansiDim, "granted "+refusal.Needs+" — ask again and it will go through"))
		}
	}
}

// parseScope reads back the "domain:access" form an event carries.
func parseScope(s string) (harness.Scope, error) {
	domain, access, found := strings.Cut(s, ":")
	if !found {
		return harness.Scope{}, fmt.Errorf("malformed scope %q", s)
	}
	var mask harness.Access
	for _, name := range strings.Split(access, "+") {
		switch name {
		case "see":
			mask |= harness.See
		case "change":
			mask |= harness.Change
		case "run":
			mask |= harness.Run
		case "drop":
			mask |= harness.Drop
		default:
			return harness.Scope{}, fmt.Errorf("unknown access %q", name)
		}
	}
	return harness.Need(harness.Domain(domain), mask), nil
}
