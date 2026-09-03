package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	harness "github.com/webhookrelay/agent-server-harness"
)

func runTools(argv []string) error {
	fs := flag.NewFlagSet("tools", flag.ExitOnError)
	var o options
	o.bind(fs)
	full := fs.Bool("full", false, "also print each tool's parameters and purpose")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: relayagent tools [flags]\n\n"+
			"Shows every tool, the permission it needs, and which grants permit it.\n"+
			"A tool a grant does not permit is never shown to the model.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}

	a, err := o.build()
	if err != nil {
		return err
	}

	grants := []harness.Grant{harness.Advisor, harness.Assistant, harness.Custodian}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)

	fmt.Fprintln(w, "TOOL\tNEEDS\tADVISOR\tASSISTANT\tCUSTODIAN")
	for _, tool := range a.Kit().Tools() {
		marks := make([]string, 0, len(grants))
		for _, g := range grants {
			if g.Permits(tool.Needs) {
				marks = append(marks, "yes")
			} else {
				marks = append(marks, "-")
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", tool.Name, tool.Needs, strings.Join(marks, "\t"))
	}
	if err := w.Flush(); err != nil {
		return err
	}

	fmt.Printf("\n%d tools. This session (%s) can use %d of them.\n",
		len(a.Kit().Tools()), a.Grant().Label(), len(a.Kit().Available(a.Grant())))
	if !o.destructive {
		fmt.Println("Deleting tools are not registered; add -destructive to include them.")
	}

	if *full {
		fmt.Println()
		for _, tool := range a.Kit().Tools() {
			fmt.Printf("── %s  (%s)\n", tool.Name, tool.Needs)
			fmt.Printf("%s\n", wrap(tool.Purpose, 76, "   "))
			for _, f := range tool.Params.Fields() {
				flag := ""
				if f.IsRequired() {
					flag = " (required)"
				}
				if choices := f.Choices(); len(choices) > 0 {
					flag += " [" + strings.Join(choices, "|") + "]"
				}
				fmt.Printf("   - %s: %s%s\n", f.Name(), f.Kind(), flag)
			}
			fmt.Println()
		}
	}
	return nil
}

func runPlaybooks(argv []string) error {
	fs := flag.NewFlagSet("playbooks", flag.ExitOnError)
	var o options
	o.bind(fs)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: relayagent playbooks [flags]\n\n"+
			"Lists the playbooks loaded from -playbooks. Only their names and summaries\n"+
			"go into the prompt; the agent opens a body on demand.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}

	a, err := o.build()
	if err != nil {
		return err
	}
	if a.Playbooks().Len() == 0 {
		fmt.Println("No playbooks loaded. Point -playbooks at a checkout of")
		fmt.Println("https://github.com/webhookrelay/skills, or set PLAYBOOKS_DIR.")
		return nil
	}
	for _, p := range a.Playbooks().All() {
		fmt.Printf("── %s (%d example files)\n", p.Name, len(p.Files))
		fmt.Printf("%s\n\n", wrap(strings.Join(strings.Fields(p.Summary), " "), 76, "   "))
	}
	return nil
}

func runCheck(argv []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	var o options
	o.bind(fs)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: relayagent check [flags]\n\n"+
			"Verifies configuration end to end. Calls the Webhook Relay API once;\n"+
			"does not call the model, so it costs nothing.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}

	report := func(ok bool, label, detail string) {
		mark := "✗"
		if ok {
			mark = "✓"
		}
		fmt.Printf("%s %-22s %s\n", mark, label, detail)
	}

	switch {
	case o.baseURL != "":
		report(true, "model endpoint", fmt.Sprintf("%s serving %s", o.baseURL, o.model))
	case os.Getenv("ANTHROPIC_API_KEY") != "":
		report(true, "model credentials", "ANTHROPIC_API_KEY is set")
	default:
		report(false, "model credentials",
			"ANTHROPIC_API_KEY is unset — set it, run 'ant auth login', or pass -base-url")
	}
	switch {
	case os.Getenv("RELAY_KEY") != "" && os.Getenv("RELAY_SECRET") != "":
		report(true, "account credentials", "RELAY_KEY and RELAY_SECRET are set")
	case os.Getenv("RELAY_API_KEY") != "":
		report(true, "account credentials", "RELAY_API_KEY is set")
	default:
		report(false, "account credentials", "set RELAY_KEY and RELAY_SECRET, or RELAY_API_KEY")
	}
	if os.Getenv("EXA_API_KEY") != "" {
		report(true, "web search", "EXA_API_KEY is set")
	} else {
		report(true, "web search", "EXA_API_KEY unset — web_search and web_research will not be offered")
	}

	a, err := o.build()
	if err != nil {
		report(false, "wiring", err.Error())
		return err
	}
	report(true, "model", a.Model())
	report(true, "grant", a.Grant().String())
	report(true, "tools", fmt.Sprintf("%d registered, %d usable by this grant",
		len(a.Kit().Tools()), len(a.Kit().Available(a.Grant()))))
	if a.store != nil {
		report(true, "conversations", fmt.Sprintf("stored in %s; -resume continues the last one", o.db))
	} else {
		report(true, "conversations", "in memory — set -db or RELAYAGENT_DB to make them resumable")
	}

	if a.Playbooks().Len() > 0 {
		report(true, "playbooks", fmt.Sprintf("%d loaded: %s",
			a.Playbooks().Len(), strings.Join(a.Playbooks().Names(), ", ")))
	} else {
		report(true, "playbooks", "none loaded — set -playbooks or PLAYBOOKS_DIR")
	}

	entries, bytes := a.Workspace().Usage()
	report(true, "workspace", fmt.Sprintf("in memory, %d files, %d bytes, no disk backing",
		entries, bytes))

	// One real API call, so a bad key fails here rather than mid-conversation.
	// It reads routing rather than account details: /v1/user/info does not
	// answer for key/secret credentials — it serves the dashboard page — so
	// probing with it reported working credentials as broken.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := a.Kit().Run(ctx, harness.Call{Tool: "relay_buckets", Grant: a.Grant()})
	if out.Failed {
		report(false, "Webhook Relay API", out.Body)
		if strings.Contains(out.Label, "not authenticated") {
			fmt.Println("\n  The API served a web page instead of data. Usually that means a " +
				"key or\n  secret that is truncated or wrong — check both are complete at\n" +
				"  https://my.webhookrelay.com/tokens.")
		}
		return fmt.Errorf("could not reach the Webhook Relay API")
	}
	report(true, "Webhook Relay API", out.Label)

	// Account details are informational: an account this agent can configure
	// but cannot name is odd, not broken.
	if info := a.Kit().Run(ctx, harness.Call{Tool: "relay_account", Grant: a.Grant()}); info.Failed {
		report(true, "account details", "unavailable for these credentials (key/secret cannot "+
			"read /v1/user/info); everything else works")
	} else {
		report(true, "account details", info.Label)
	}
	return nil
}

// wrap reflows text to width with a fixed indent, for readable help output.
func wrap(text string, width int, indent string) string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return ""
	}
	var out strings.Builder
	line := indent
	for _, word := range words {
		if len(line)+len(word)+1 > width && line != indent {
			out.WriteString(line + "\n")
			line = indent
		}
		if line != indent {
			line += " "
		}
		line += word
	}
	out.WriteString(line)
	return out.String()
}
