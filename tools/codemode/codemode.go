// Package codemode lets the agent run one JavaScript program that makes many
// tool calls, instead of spending a model round trip on each call. The win is
// real exactly when round trips dominate: bulk edits, create-then-wire
// sequences, sweeps across resources.
//
// The security premise does not move. The program runs in goja — an
// interpreter with no filesystem, network, process or module authority — and
// the ONLY thing bound into it is a `tools` object whose entries dispatch
// through Kit.Run. Every in-program call is authorized against the session's
// grant, passes the full guard chain (Restrict rules, metrics, recording,
// approval guards), and tools the grant does not permit are not bound at all
// — the same invariant the model-facing tool list keeps. Code mode changes
// the calling convention, never the authority.
//
// Wiring is two-step, because the group needs the finished kit it will
// dispatch into:
//
//	code := codemode.New(codemode.Options{})
//	kit, _ := harness.NewKit(relaytools.Tools(api, ...), code.Tools())
//	kit = kit.Guarded(guards...)
//	code.Bind(kit) // bind the GUARDED kit, or programs bypass the chain
//
// Grant Need(codemode.Domain, harness.Run) to enable execution, and append
// codemode.PromptGuide to harness.Brief.Extra so the model knows when to
// reach for it.
package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	harness "github.com/webhookrelay/agent-server-harness"
)

// Domain is the permission domain for code mode, declared here like
// tools/fs's: the harness does not assume code execution exists, and a grant
// only mentions it when a host wired the group in deliberately.
const Domain harness.Domain = "code"

// PromptGuide is the nudge a host appends to harness.Brief.Extra. It stays
// short on purpose — the full catalog is behind code_docs, so the prompt
// carries the routing decision, not the reference manual.
const PromptGuide = `## Code mode

When one request needs several tool calls — creating and wiring multiple
resources, applying the same change across many, or read-modify-write chains —
write one JavaScript program and run it with code_execute instead of issuing
the calls one at a time. The tools.* arguments are identical to the top-level
tool schemas already shown to you; use those schemas directly. Call code_docs
only when an exact callable signature is unavailable or after a schema error,
and do not look up the same signature twice. For a single action, call the tool
directly; a program is overhead there.

code_docs is a top-level lookup tool and is not callable as tools.code_docs
inside a program. Look up a missing signature before code_execute, then use it.

Programs are synchronous: assign the direct result of tools.some_tool({...});
never use await or async, and never spend a call on a throwaway syntax probe.

Keep the program and its result small: perform the required realistic test
once, add more cases only to diagnose a failure or when the user asks, and
return only the IDs, endpoint URLs and test outcome needed for the final reply.
Do not log or return every intermediate read and successful test response.`

// Options bound a program's execution.
type Options struct {
	// PerCallTimeout bounds one in-program tool call, resetting on each call
	// so a fifty-call batch is not charged against one global clock while a
	// single hung call still interrupts. Zero means 20s.
	PerCallTimeout time.Duration
	// MaxToolCalls caps calls per program. Zero means 50.
	MaxToolCalls int
	// MaxResultBytes caps what a program's result feeds the model. Zero
	// means 48 KiB.
	MaxResultBytes int
	// Askable widens which tools are VISIBLE in the program catalog beyond
	// the session grant — nothing more. Calls to them still dispatch with
	// the session's grant, so they refuse unless an approval guard
	// (harness.AskFirst) widens the call. This is the ask-mode: leave it
	// zero and the catalog shows exactly what the grant permits.
	Askable harness.Grant
}

func (o Options) withDefaults() Options {
	if o.PerCallTimeout <= 0 {
		o.PerCallTimeout = 20 * time.Second
	}
	if o.MaxToolCalls <= 0 {
		o.MaxToolCalls = 50
	}
	if o.MaxResultBytes <= 0 {
		o.MaxResultBytes = 48 << 10
	}
	return o
}

// Group is the code-mode tool group. New, then include Tools() in the kit,
// then Bind the finished kit.
type Group struct {
	opts Options
	kit  atomic.Pointer[harness.Kit]
}

// New builds the group.
func New(opts Options) *Group {
	return &Group{opts: opts.withDefaults()}
}

// Bind hands the group the kit its programs dispatch into. Bind the final,
// guarded kit: Guarded returns a copy, and binding the pre-guard kit would
// let programs skip the chain.
func (g *Group) Bind(kit *harness.Kit) { g.kit.Store(kit) }

// Tools returns the group: code_execute and code_docs.
func (g *Group) Tools() []harness.Tool {
	return []harness.Tool{g.executeTool(), g.docsTool()}
}

// visible lists the tools a program may call: what the grant (plus the
// Askable widening, if any) permits, minus this package's own tools — a
// program spawning programs is a stack, not a plan.
func (g *Group) visible(grant harness.Grant) []harness.Tool {
	kit := g.kit.Load()
	if kit == nil {
		return nil
	}
	catalog := grant
	if !g.opts.Askable.Empty() {
		catalog = grant.Plus(g.opts.Askable.Scopes()...)
	}
	var out []harness.Tool
	for _, t := range kit.Available(catalog) {
		if t.Needs.Domain == Domain {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (g *Group) executeTool() harness.Tool {
	return harness.Tool{
		Name: "code_execute",
		Purpose: "Run one synchronous JavaScript program that makes several tool calls in a " +
			"single step. Use this when the task needs multiple calls — creating and wiring " +
			"several resources, applying one change across many, or read-modify-write " +
			"chains; for a single action call the tool directly instead. Rules: call tools " +
			"as tools.tool_name({...}) and use the returned value directly — the runtime is " +
			"synchronous, never write await, async or Promises. A failed call throws; use " +
			"try/catch to handle it and continue. Keep context small: do the required " +
			"realistic test once, avoid optional test matrices, log only actionable " +
			"failures, and return only IDs, endpoint URLs and final test outcomes. The " +
			"tools.* arguments match the top-level tool schemas; call code_docs only " +
			"when a signature is unavailable or a schema error proves it is needed.",
		Params: harness.Object(
			harness.Text("code", "The program body. It runs inside a function, so use "+
				"return for the result. Synchronous example: const x = "+
				"tools.some_tool({...}); return {id: x.id}; Never use await and never "+
				"send a throwaway probe program.").Required(),
		),
		Needs: harness.Need(Domain, harness.Run),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Code string `json:"code"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if strings.TrimSpace(a.Code) == "" {
				return harness.Problem("code is required"), nil
			}
			kit := g.kit.Load()
			if kit == nil {
				return harness.Problem("code mode is not wired up in this host; " +
					"tell the user, and use the individual tools instead."), nil
			}
			// Fail closed: without the call's grant there is no authority to
			// dispatch under, and guessing would widen by accident.
			grant, ok := harness.CallGrant(ctx)
			if !ok {
				return harness.Problem("code mode could not determine this session's " +
					"permissions; use the individual tools instead."), nil
			}
			return g.run(ctx, kit, grant, a.Code), nil
		},
	}
}

func (g *Group) docsTool() harness.Tool {
	return harness.Tool{
		Name: "code_docs",
		Purpose: "Look up a missing tool signature for a code_execute program. The " +
			"tools.* arguments match the top-level tool schemas already shown, so do not " +
			"call this preemptively or repeat a lookup. Pass tool for one exact signature; " +
			"use query to discover a name only when needed. With no arguments it lists " +
			"every callable name, which is usually more context than necessary.",
		Params: harness.Object(
			harness.Text("query", "Optional substring to filter tools by name or purpose."),
			harness.Text("tool", "Optional exact tool name for its full signature."),
		),
		Needs: harness.Need(Domain, harness.See),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Query string `json:"query"`
				Tool  string `json:"tool"`
				// Aliases models reach for; honoring them beats a round trip
				// spent teaching the model our parameter name.
				Name  string `json:"name"`
				Tools string `json:"tools"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Tool == "" {
				if a.Name != "" {
					a.Tool = a.Name
				} else if a.Tools != "" {
					a.Tool = a.Tools
				}
			}
			grant, ok := harness.CallGrant(ctx)
			if !ok {
				return harness.Problem("code mode could not determine this session's permissions."), nil
			}
			tools := g.visible(grant)
			if len(tools) == 0 {
				return harness.Say("No tools are callable from programs in this session.").
					As("empty catalog"), nil
			}

			if a.Tool != "" {
				for _, t := range tools {
					if t.Name == a.Tool {
						return harness.Say(renderSignature(t)).As("signature of %s", t.Name), nil
					}
				}
				return harness.Problem("No callable tool named %q. Call code_docs with no "+
					"arguments to list what exists.", a.Tool), nil
			}

			var b strings.Builder
			matched := 0
			query := strings.ToLower(a.Query)
			for _, t := range tools {
				if query != "" && !strings.Contains(strings.ToLower(t.Name), query) &&
					!strings.Contains(strings.ToLower(t.Purpose), query) {
					continue
				}
				matched++
				fmt.Fprintf(&b, "tools.%s(%s) — %s\n", t.Name, paramList(t), firstSentence(t.Purpose))
			}
			if matched == 0 {
				return harness.Say("Nothing matches that query; call code_docs with no " +
					"arguments for the full list.").As("no matches"), nil
			}
			return harness.Say(b.String()).As("%d callable tools", matched), nil
		},
	}
}

func renderSignature(t harness.Tool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "tools.%s({...})\n%s\n\nParameters:\n", t.Name, t.Purpose)
	fields := t.Params.Fields()
	if len(fields) == 0 {
		b.WriteString("  (none — call with {} or no argument)\n")
	}
	for _, f := range fields {
		required := ""
		if f.IsRequired() {
			required = ", required"
		}
		choices := ""
		if len(f.Choices()) > 0 {
			choices = " one of: " + strings.Join(f.Choices(), ", ")
		}
		fmt.Fprintf(&b, "  %s (%s%s): %s%s\n", f.Name(), f.Kind(), required, f.Description(), choices)
	}
	return b.String()
}

func paramList(t harness.Tool) string {
	fields := t.Params.Fields()
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		name := f.Name()
		if !f.IsRequired() {
			name += "?"
		}
		names = append(names, name)
	}
	sort.SliceStable(names, func(i, j int) bool {
		return !strings.HasSuffix(names[i], "?") && strings.HasSuffix(names[j], "?")
	})
	return "{" + strings.Join(names, ", ") + "}"
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i+1]
	}
	if len(s) > 140 {
		return s[:140] + "…"
	}
	return s
}
