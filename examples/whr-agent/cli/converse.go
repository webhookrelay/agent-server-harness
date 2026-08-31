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

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
)

func runAsk(argv []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	var o options
	o.bind(fs)
	quiet := fs.Bool("quiet", false, "print only the agent's prose, no tool activity")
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
	if conv.Resumed && !*quiet {
		fmt.Fprintf(os.Stderr, "resuming %s (%d messages)\n", conv.ID, conv.Restored)
	}

	if err := conv.SendWith(prompt, images...); err != nil {
		return err
	}
	_, err = stream(conv.Session, os.Stdout, *quiet, nil)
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

	fmt.Printf("Webhook Relay agent — %s, %d tools available, %d playbooks loaded.\n",
		a.Grant().Label(), len(a.Kit().Available(a.Grant())), a.Playbooks().Len())
	switch {
	case a.store == nil:
		fmt.Println("This conversation is in memory only; -db makes it survive a restart.")
	case conv.Resumed:
		fmt.Printf("Resumed conversation %s — %d messages restored.\n", conv.ID, conv.Restored)
	default:
		fmt.Printf("Conversation %s — resume it later with -db %s -session %s\n",
			conv.ID, a.options.db, conv.ID)
	}
	if entries := a.Workspace().List(); len(entries) > 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Path)
		}
		fmt.Printf("In its workspace: %s\n", strings.Join(names, ", "))
	}
	fmt.Println("Ctrl-D or /quit to leave.")

	fmt.Println("/attach <path> queues an image for your next message.")
	fmt.Println("While the agent is working: /stop <child> stops one sub-agent, " +
		"/stop stops the turn, /children lists what is running.")

	// One reader owns stdin, because the console has to stay usable *during* a
	// turn: stopping a sub-agent is worthless if you can only type between them.
	lines := readLines(os.Stdin)
	var pending []llm.Attachment

	for {
		if len(pending) > 0 {
			fmt.Printf("\n[%d image(s) attached] > ", len(pending))
		} else {
			fmt.Print("\n> ")
		}
		line, ok := <-lines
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
		case line == "/grant":
			fmt.Println(a.Grant())
			continue
		case line == "/session":
			fmt.Println(conv.ID)
			continue
		case line == "/children":
			printChildren(os.Stdout, session)
			continue
		case strings.HasPrefix(line, "/attach "):
			image, err := readImage(strings.TrimSpace(strings.TrimPrefix(line, "/attach ")))
			if err != nil {
				fmt.Printf("could not attach: %v\n", err)
				continue
			}
			pending = append(pending, image)
			fmt.Printf("Attached %s (%s, %d bytes). It goes with your next message.\n",
				image.Name, image.MediaType, len(image.Data))
			continue
		}

		if err := session.SendWith(line, pending...); err != nil {
			// The attachments are kept on failure so a rejected message can be
			// retried with different words rather than re-attached from scratch.
			return err
		}
		pending = nil
		refusals, err := stream(session, os.Stdout, *quiet, lines)
		if err != nil {
			return err
		}
		offerElevation(session, refusals, lines)
	}
}

// readLines turns stdin into a channel so the event loop can select on both it
// and the session's events.
func readLines(from *os.File) <-chan string {
	lines := make(chan string)
	go func() {
		defer close(lines)
		in := bufio.NewScanner(from)
		in.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for in.Scan() {
			lines <- in.Text()
		}
	}()
	return lines
}

// stream prints a turn's events and returns whatever the session was refused,
// so the caller can offer to allow it. Lines typed while the turn runs are
// control commands, not conversation — that is the only way to stop one
// sub-agent while its siblings carry on.
func stream(session *harness.Session, out *os.File, quiet bool, lines <-chan string) ([]harness.Event, error) {
	var refusals []harness.Event
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				// stdin closed; keep rendering the turn to its end.
				lines = nil
				continue
			}
			control(session, out, line)
		case event, ok := <-session.Events():
			if !ok {
				return refusals, nil
			}
			// Every event carrying a child id is a sub-agent's work, not the
			// parent's, so it is labelled and indented under the delegation.
			indent, label := "  ", ""
			if event.Child != "" {
				indent, label = "      ", event.Child+" "
			}
			switch event.Type {
			case harness.EventText:
				fmt.Fprintf(out, "\n%s%s%s\n", indent, label, event.Text)
			case harness.EventChildStart:
				fmt.Fprintf(out, "  ⇣ %s — %s   [/stop %s]\n", event.Child, event.Text, event.Child)
			case harness.EventChildDone:
				fmt.Fprintf(out, "  ⇡ %s %s%s\n", event.Child, event.Reason, spend(event.Usage))
			case harness.EventToolCall:
				if !quiet {
					fmt.Fprintf(out, "%s· %s%s\n", indent, label, event.Tool)
				}
			case harness.EventToolResult:
				if !quiet {
					marker := "→"
					if event.IsError {
						marker = "✗"
					}
					fmt.Fprintf(out, "%s  %s %s%s\n", indent, marker, label, event.Summary)
				}
			case harness.EventRefused:
				refusals = append(refusals, event)
				fmt.Fprintf(out, "%s  ⊘ %s%s refused — needs %s\n", indent, label, event.Tool, event.Needs)
			case harness.EventError:
				fmt.Fprintf(out, "\n%s!! %s%s\n", indent, label, event.Text)
			case harness.EventDone:
				if !quiet && event.Usage != nil {
					fmt.Fprintf(out, "\n[%s · %d steps, %d tool calls%s]\n",
						event.Reason, event.Usage.Iterations, event.Usage.ToolCalls, spend(event.Usage))
				}
				return refusals, nil
			}
		}
	}
}

// control handles a line typed while the agent is working.
func control(session *harness.Session, out *os.File, line string) {
	line = strings.TrimSpace(line)
	switch {
	case line == "":
	case line == "/children":
		printChildren(out, session)
	case line == "/stop":
		if err := session.CancelTurn(); err != nil {
			fmt.Fprintf(out, "  (%v)\n", err)
		}
	case strings.HasPrefix(line, "/stop "):
		id := strings.TrimSpace(strings.TrimPrefix(line, "/stop "))
		if err := session.CancelChild(id); err != nil {
			fmt.Fprintf(out, "  (%v)\n", err)
			return
		}
		// The stop is a request: the agent still decides what to do with the
		// partial evidence, so say that rather than claiming it is dead.
		fmt.Fprintf(out, "  ⏹ asked %s to stop; the agent will work with what it returned\n", id)
	default:
		fmt.Fprintf(out, "  (the agent is working — /stop <child>, /stop, or /children)\n")
	}
}

func printChildren(out *os.File, session *harness.Session) {
	children := session.Children()
	if len(children) == 0 {
		fmt.Fprintln(out, "  (no sub-agents running)")
		return
	}
	for _, child := range children {
		state := "working"
		if child.Stopping {
			state = "stopping"
		}
		fmt.Fprintf(out, "  %s [%s] %s\n      task: %s\n      now:  %s\n",
			child.ID, state, child.Tool, child.Task, child.Activity)
	}
}

// spend renders tokens with the cache hit rate, which is the number worth
// watching: a fan-out that misses the cache costs far more than one that does.
func spend(usage *harness.UsageTotals) string {
	if usage == nil {
		return ""
	}
	line := fmt.Sprintf(", %d in / %d out tokens", usage.InputTokens, usage.OutputTokens)
	if cached := usage.CacheRead + usage.CacheWrite; cached > 0 {
		total := usage.InputTokens + cached
		line += fmt.Sprintf(", %d cached (%.0f%% hit)", cached, 100*float64(usage.CacheRead)/float64(total))
	}
	return line
}

// offerElevation asks whether to widen the session's grant by exactly what was
// refused. This is the approval loop a product would render as a button: the
// refusal already names the missing access, so the question can be specific
// rather than "let the agent do more?".
func offerElevation(session *harness.Session, refusals []harness.Event, lines <-chan string) {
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
		fmt.Printf("\nAllow %s for the rest of this conversation? [y/N] ", refusal.Needs)
		answer, ok := <-lines
		if !ok {
			return
		}
		if strings.EqualFold(strings.TrimSpace(answer), "y") {
			if err := session.Widen(scope); err != nil {
				fmt.Printf("could not widen: %v\n", err)
				continue
			}
			fmt.Printf("Granted %s. Ask again and it will go through.\n", refusal.Needs)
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
