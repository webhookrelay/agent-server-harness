package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	whragent "github.com/webhookrelay/agent-server-harness/examples/whr-agent"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/sessionstore"
)

// runSessions reads the store and nothing else. It needs no Webhook Relay key
// and calls no model, so an operator can look at what happened on a machine
// that holds no credentials at all.
func runSessions(argv []string) error {
	fs := flag.NewFlagSet("sessions", flag.ExitOnError)
	db := fs.String("db", os.Getenv("RELAYAGENT_DB"), "SQLite `file` conversations are stored in")
	limit := fs.Int("n", 20, "how many conversations to list")
	drop := fs.Bool("delete", false, "with an id, delete that conversation instead of showing it")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: relayagent sessions [flags] [id]\n\n"+
			"Without an id, lists stored conversations, newest first. With one, shows what\n"+
			"was asked and what the agent did. Reads the database only: no API key, no\n"+
			"model call, nothing to pay for.\n\n"+
			"Resume one with: relayagent chat -db <file> -session <id>\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if *db == "" {
		return fmt.Errorf("-db is required (or set RELAYAGENT_DB)")
	}

	store, err := whragent.OpenSQLite(*db)
	if err != nil {
		return err
	}
	ctx := context.Background()

	if id := fs.Arg(0); id != "" {
		if *drop {
			if err := store.Delete(ctx, id); err != nil {
				return err
			}
			fmt.Printf("Conversation %s deleted.\n", id)
			return nil
		}
		return showSession(ctx, store, id)
	}
	return listSessions(ctx, store, *db, *limit)
}

func listSessions(ctx context.Context, store *sessionstore.Store, db string, limit int) error {
	records, err := store.Sessions(ctx, limit, 0)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		fmt.Printf("%s holds no conversations yet.\n", db)
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tUPDATED\tGRANT\tTURNS\tTOOLS\tTOKENS\tCACHE\tLAST STOP")
	for _, r := range records {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d in / %d out\t%s\t%s\n",
			r.ID, r.UpdatedAt.Local().Format("2006-01-02 15:04"), orDash(r.Grant),
			r.Turns, r.ToolCalls, r.InputTokens, r.OutputTokens,
			cacheRate(r), orDash(r.LastStopCause))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Printf("\n%d conversation(s). Resume one with: relayagent chat -db %s -session <id>\n",
		len(records), db)
	return nil
}

func showSession(ctx context.Context, store *sessionstore.Store, id string) error {
	records, err := store.Sessions(ctx, 500, 0)
	if err != nil {
		return err
	}
	var header *sessionstore.SessionRecord
	for i := range records {
		if records[i].ID == id {
			header = &records[i]
			break
		}
	}
	if header == nil {
		return fmt.Errorf("no conversation %q in this database", id)
	}

	fmt.Printf("── %s\n", header.ID)
	fmt.Printf("   started %s, last active %s\n",
		header.CreatedAt.Local().Format(time.RFC822), header.UpdatedAt.Local().Format(time.RFC822))
	fmt.Printf("   grant %s · %d turns · %d tool calls · %d in / %d out tokens · cache %s · last stop %s\n\n",
		orDash(header.Grant), header.Turns, header.ToolCalls,
		header.InputTokens, header.OutputTokens, cacheRate(*header), orDash(header.LastStopCause))

	prompts, err := store.Prompts(ctx, id, 0)
	if err != nil {
		return err
	}
	calls, err := store.ToolCalls(ctx, id, 500)
	if err != nil {
		return err
	}

	for _, p := range prompts {
		fmt.Printf("→ %s  %s\n", p.AcceptedAt.Local().Format("15:04:05"), oneLine(p.Text, 100))
		// An accepted prompt with no settled time is one the process died
		// holding. Saying so is the point of storing admissions at all.
		if p.SettledAt == nil {
			fmt.Printf("   [%s — never finished; resuming this conversation replays it]\n", p.State)
		} else if p.StopCause != "" && p.StopCause != "complete" {
			fmt.Printf("   [stopped: %s]\n", p.StopCause)
		}
	}
	if len(calls) > 0 {
		fmt.Printf("\nTool calls (%d):\n", len(calls))
		for _, c := range calls {
			marker := "→"
			switch {
			case c.Refused:
				marker = "⊘"
			case c.Failed:
				marker = "✗"
			}
			detail := c.Summary
			if c.Refused && c.Missing != "" {
				detail = "refused — needs " + c.Missing
			}
			fmt.Printf("  %s %-28s %s\n", marker, c.Tool, oneLine(detail, 80))
		}
	}
	return nil
}

// cacheRate is the number worth watching: a conversation that stops hitting
// the cache costs several times more per turn than one that keeps hitting it.
func cacheRate(r sessionstore.SessionRecord) string {
	if r.CacheReadTokens == 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", 100*llm.HitRate(r.InputTokens, r.CacheReadTokens, r.CacheWriteTokens))
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func oneLine(s string, width int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= width {
		return s
	}
	return s[:width] + "…"
}
