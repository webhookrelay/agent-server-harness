package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	harness "github.com/webhookrelay/agent-server-harness"
)

func runAsk(argv []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	var o options
	o.bind(fs)
	quiet := fs.Bool("quiet", false, "print only the agent's prose, no tool activity")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: relayagent ask [flags] <prompt>\n\n"+
			"Answers one prompt and exits. With no prompt argument, reads it from stdin.\n\n")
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

	a, err := build(&o)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	session, err := harness.NewSession(ctx, a.setup(), a.budget)
	if err != nil {
		return err
	}
	defer session.Close()

	if err := session.Send(prompt); err != nil {
		return err
	}
	_, err = stream(session, os.Stdout, *quiet)
	return err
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

	a, err := build(&o)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	session, err := harness.NewSession(ctx, a.setup(), a.budget)
	if err != nil {
		return err
	}
	defer session.Close()

	fmt.Printf("Webhook Relay agent — %s, %d tools available, %d playbooks loaded.\n",
		a.grant.Label(), len(a.kit.Available(a.grant)), a.guides.Len())
	if entries := a.notes.List(); len(entries) > 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Path)
		}
		fmt.Printf("In its workspace: %s\n", strings.Join(names, ", "))
	}
	fmt.Println("Ctrl-D or /quit to leave.")

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64<<10), 1<<20)

	for {
		fmt.Print("\n> ")
		if !in.Scan() {
			fmt.Println()
			return in.Err()
		}
		line := strings.TrimSpace(in.Text())
		switch line {
		case "":
			continue
		case "/quit", "/exit":
			return nil
		case "/grant":
			fmt.Println(a.grant)
			continue
		}

		if err := session.Send(line); err != nil {
			return err
		}
		refusals, err := stream(session, os.Stdout, *quiet)
		if err != nil {
			return err
		}
		offerElevation(session, refusals, in)
	}
}

// stream prints a turn's events and returns whatever the session was refused,
// so the caller can offer to allow it.
func stream(session *harness.Session, out *os.File, quiet bool) ([]harness.Event, error) {
	var refusals []harness.Event
	for event := range session.Events() {
		switch event.Type {
		case harness.EventText:
			fmt.Fprintf(out, "\n%s\n", event.Text)
		case harness.EventToolCall:
			if !quiet {
				fmt.Fprintf(out, "  · %s\n", event.Tool)
			}
		case harness.EventToolResult:
			if !quiet {
				marker := "→"
				if event.IsError {
					marker = "✗"
				}
				fmt.Fprintf(out, "    %s %s\n", marker, event.Summary)
			}
		case harness.EventRefused:
			refusals = append(refusals, event)
			fmt.Fprintf(out, "    ⊘ %s refused — needs %s\n", event.Tool, event.Needs)
		case harness.EventError:
			fmt.Fprintf(out, "\n!! %s\n", event.Text)
		case harness.EventDone:
			if !quiet && event.Usage != nil {
				fmt.Fprintf(out, "\n[%s · %d steps, %d tool calls, %d in / %d out tokens]\n",
					event.Reason, event.Usage.Iterations, event.Usage.ToolCalls,
					event.Usage.InputTokens, event.Usage.OutputTokens)
			}
			return refusals, nil
		}
	}
	return refusals, nil
}

// offerElevation asks whether to widen the session's grant by exactly what was
// refused. This is the approval loop a product would render as a button: the
// refusal already names the missing access, so the question can be specific
// rather than "let the agent do more?".
func offerElevation(session *harness.Session, refusals []harness.Event, in *bufio.Scanner) {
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
		if !in.Scan() {
			return
		}
		if strings.EqualFold(strings.TrimSpace(in.Text()), "y") {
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
