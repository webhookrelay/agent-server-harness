---
name: expanding-capabilities
description: >-
  Extend the Webhook Relay agent harness beyond a single tool — add a permission
  domain, create a new tool-group package, write a guard for approval or rate
  limiting or redaction, add an LLM provider, load playbooks, or give the agent
  a new kind of memory. Explains when a new domain is warranted versus reusing
  one, the dependency rule the root package must keep, and how to widen a grant
  safely. Use when a capability does not fit any existing domain or package, or
  when adding cross-cutting behaviour around every tool call. Triggers: "new
  domain", "new tool package", "add a guard", "middleware", "human in the loop",
  "approval flow", "rate limit the agent", "add a provider", "support OpenAI",
  "give the agent memory", "new grant".
---

# Expanding capabilities

Adding one tool to an existing group: read `building-tools` instead. This is for
the structural changes.

## The dependency rule

The root `harness` package imports **neither `tools/...` nor `workspace`**. It
defines `Tool`, `Scope`, `Grant`, `Kit`, `Session` and knows nothing about what
the agent can actually reach.

That direction is the whole point: **what the agent can do is assembled by the
host**, not assumed by the harness. Never import a tool package from the root to
"make wiring easier". If you find yourself wanting to, the thing you want is
probably a `Guard`.

Tool packages depend on `harness`. Nothing depends on a tool package except the
host that assembles them.

## Adding a permission domain

A domain is a unit a **person** grants. Before adding one, check the test:

> Would an operator sensibly want to allow this without allowing the neighbours?

If yes, it is a domain. `logs` is separate from `routing` because reading
customer traffic is a different decision from reading configuration — plenty of
operators would grant one and not the other. `inputs` is *not* a domain
separate from `outputs`, because nobody wants an agent that can edit one and
not the other.

Adding one is three edits:

```go
// scope.go
const DomainSecrets Domain = "secrets"

// grant.go — decide which presets get it, and with what access.
// Anything above Locked gets See on read-only domains via readEverything().
func readEverything() []Scope {
    return []Scope{ ..., Need(DomainSecrets, See) }
}
```

Then decide deliberately whether `Assistant` gets `Change` on it. Adding a
domain to `readEverything()` widens **every** grant at once — that is the point
of the helper, and it is also the way to widen the agent by accident. If the
domain is sensitive, leave it out and add it explicitly per preset.

`TestAdvisorSeesNothingThatMutates` will catch a mutating tool that slips into
the advisor grant, but nothing catches "advisor can now read secrets" except
you, at review time.

## Adding a tool-group package

Follow the layout of `examples/whr-agent/docs` — it is the smallest complete example.

```
tools/yourthing/
    yourthing.go     // package doc, Options, Tools(), shared helpers
    tools.go         // the tools themselves, if there are more than a few
    yourthing_test.go
```

The package doc carries the security argument. Write it before the code:

```go
// Package docs gives the agent read access to the official Webhook Relay
// documentation, and nothing else.
//
// The host allowlist is a constant, not configuration: this tool exists so the
// agent can ground product answers in what the site actually says, and a
// configurable host would quietly turn it into a general-purpose fetcher with
// none of the guards the web package carries.
package docs
```

The entry point is always:

```go
type Options struct { ... }

func Tools(deps ..., opts Options) []harness.Tool
```

**Take dependencies as parameters, never construct them.** A tool group that
reads an environment variable or dials a database has taken a decision that
belongs to the host, and has made itself untestable.

Register it in `cmd/relayagent/main.go` `build()` and in `wiring_smoke_test.go`
`fullKit()`, so the preset-partitioning tests cover it.

## Writing a guard

Guards are middleware over `Kit.Run`. They see **every** call including refused
ones, and may rewrite the call before passing it on.

```go
type Runner func(ctx context.Context, call Call) Output
type Guard  func(next Runner) Runner
```

```go
kit = kit.Guarded(
    harness.LimitDuration(30*time.Second),
    harness.Record(auditFn),
    yourGuard(),
)
```

Guards compose outermost-first: the first added is the outermost, and the grant
check is inside all of them. `Guarded` returns a copy, so a per-request guard
does not disturb a shared kit.

A guard is the right tool when the behaviour applies to *every* call:

| Want | Guard |
|---|---|
| Approval before an over-grant call | `AskFirst`, or your own that widens `call.Grant` |
| Argument-level denial ("never touch prod-*") | `Restrict` with `ArgRule`s — deny-only, layered over the grant |
| Audit trail | `Record` |
| Per-call timeout | `LimitDuration` |
| Rate limiting | yours — count by `call.Tool`, refuse over the limit |
| Redacting arguments before logging | yours — read `call.Args` |
| Blocking a specific argument shape | yours — parse `call.Args`, return a `Problem` |

That last row is how you get argument-level policy, which the static scope model
deliberately does not provide. `Call.Args` is right there.

```go
func blockProductionBuckets(protected []string) harness.Guard {
    return func(next harness.Runner) harness.Runner {
        return func(ctx context.Context, call harness.Call) harness.Output {
            if call.Needs.Access&harness.Drop == 0 {
                return next(ctx, call)
            }
            var a struct{ Ref string `json:"ref"` }
            _ = json.Unmarshal(call.Args, &a)
            if slices.Contains(protected, a.Ref) {
                return harness.Problem(
                    "%s is protected and cannot be deleted by an agent. Ask the "+
                    "user to remove it in the dashboard.", a.Ref)
            }
            return next(ctx, call)
        }
    }
}
```

`call.Needs` is filled by the kit before any guard runs, so a guard can branch
on what is being asked for without looking the tool up.

## Human-in-the-loop: two seams, pick deliberately

- **`Session.Widen(scope)`** applies for the rest of the conversation, including
  the tool list the model is shown next turn. This is the button a product
  renders after a refusal. The refusal event already carries the exact missing
  access, so the question can be specific.
- **`AskFirst` guard** decides per call and widens by exactly the shortfall.
  A denial can carry the human's feedback, which becomes the tool result the
  model reads — steer, not just stop.
  Right for a "confirm every deletion" policy.

Do not build a third. If neither fits, the thing you want is probably a
narrower grant plus `Widen`.

## Adding an LLM provider

Implement `llm.Provider`. One method, plus a name.

The three things a provider must get right, in order of how often they are got
wrong:

1. **Carry `StopReason` through**, `max_tokens` especially. The loop refuses to
   execute tool calls from a truncated turn, and it can only do that if you
   report the truncation. Dropping it means half-written arguments get executed.
2. **Round-trip the assistant turn losslessly.** `Message.Opaque` exists for
   provider-specific blocks that must be echoed back verbatim — Anthropic
   thinking blocks, for instance. Store the provider's own representation there
   and replay it rather than reassembling from `Text` and `ToolCalls`.
3. **Classify errors.** Wrap transient failures in `llm.Retryable`. Anything not
   wrapped is terminal and ends the turn.

Also: all tool results for one assistant turn must go back in a **single** user
message. Splitting them teaches the model to stop making parallel calls.

`llm/anthropicprov/provider.go` is ~250 lines and is the reference.

## Adding memory or new storage

The agent has one store today: `workspace`, in memory, per session.

Before adding another, ask what makes `workspace` safe — no `os` calls, so a
path is a key; quota-bounded, so it cannot exhaust host memory; session-scoped,
so it cannot leak between customers; origin-tagged, so host content is
read-only to the agent and labelled untrusted on read.

A cross-session or persistent store gives up the third property and must
replace it with something. In particular a store keyed by anything the **model**
supplies is a cross-tenant leak waiting to happen: key it by the tenant the host
authenticated, from the closure, never from an argument.

## Adding a grant preset

Presets live in `grant.go` and build on each other:

```go
Assistant = Advisor.Plus(
    Need(DomainRouting, Change),
    Need(DomainFunctions, Change|Run),
    Need(DomainSchedules, Change),
).named("assistant")
```

Register it in `presets` so `GrantByName` and the CLI find it. `GrantByName`
returns an error on an unknown name rather than falling back — a mistyped grant
that silently became `Locked` looks like a broken agent, and one that silently
became `Custodian` is worse.

A host can also build one inline, which is often better than a new preset:

```go
grant := harness.Assistant.Minus(harness.Need(harness.DomainWeb, harness.See|harness.Run))
```

`BuildPrompt` derives its description from the grant, so a hand-built grant gets
an accurate prompt for free.

## Checklist

- [ ] Root package still imports no tool package: `go list -deps` to confirm.
- [ ] A new domain passes the "would an operator grant this separately" test.
- [ ] A new tool group takes its dependencies as parameters.
- [ ] The package doc states the security argument.
- [ ] Registered in `cmd/relayagent` `build()` and `wiring_smoke_test.go`.
- [ ] A new provider carries `StopReason`, round-trips `Opaque`, marks retryables.
- [ ] `go test ./...` passes.
