# Webhook Relay Agent

**An agent that runs inside your Go backend and drives Webhook Relay for your
customers.** It creates buckets and routing, writes and tests transformation
functions, diagnoses failing deliveries, and explains what it did — in plain
language, over a permission model you control.

It is a library. It runs as a goroutine in your process. It has **no filesystem,
no shell, and no in-process code execution**.

<!-- Illustrative: the tool names and stream markers are real, the session is not a capture. -->

```
$ relayagent chat -grant assistant

> stripe payment failures should go to our #billing slack, but skip test mode

  · relay_buckets
    → 3 buckets
  · playbook_open
    → opened webhook-transformations
  · web_search
    → 4 results for "stripe payment_intent.payment_failed payload"
  · relay_create_bucket
    → created bucket stripe-billing-alerts
  · relay_create_function
    → created function stripe-to-slack
  · relay_test_function
    ✗ function errored: TypeError: Cannot read property 'amount' of undefined
  · relay_update_function
    → updated function stripe-to-slack
  · relay_test_function
    → ran stripe-to-slack
  · relay_create_output
    → created output slack to https://hooks.slack.com/services/...

Done. Point Stripe at https://my.webhookrelay.com/v1/webhooks/a1b2c3d4.

Test-mode events are dropped before forwarding, and live failures arrive in
#billing as a card with the amount, the customer email and the decline reason.
I tested it against a real payment_intent.payment_failed payload — my first
attempt read the amount from the wrong nesting level, which is the error you
see above.
```

That failure in the middle is the point. The agent ran the code it wrote,
watched it break, and fixed it — in Webhook Relay's own sandbox, before any
live traffic touched it.

---

**Contents** · [What your customers get](#what-your-customers-get) ·
[Try it](#try-it) · [The CLI](#the-cli) ·
[Embedding it](#embedding-it-in-your-product) ·
[Permissions](#permissions-are-a-product-decision) ·
[Approvals](#approvals) · [Files](#can-it-read-files) ·
[Cost](#cost-and-budgets) · [Operating it](#operating-it) ·
[Security](#security) · [Extending it](#extending-it) ·
[Reference](#reference)

---

## What your customers get

| They say | It does |
|---|---|
| *"My Shopify webhooks stopped arriving."* | Reads the delivery log, finds the 500s, shows the destination's actual error and when it started |
| *"Send order events to Slack as a nice card."* | Finds the real payload in their own traffic, writes the transformation, **runs it**, fixes it, attaches it |
| *"Fan this out to our warehouse system too."* | Adds a second output, explains that both now receive every request |
| *"Ping our health endpoint every 5 minutes."* | Creates the schedule, reports the next run time |
| *"What's the difference between throttling and retries?"* | Reads the docs and answers from them, with links that resolve |
| *"Delete the old staging bucket."* | Says it isn't allowed to delete, and exactly what to remove — unless you granted that |

Two things make this more than a chat wrapper:

**It tests its own code.** `relay_test_function` executes a transformation
against a synthetic request in Webhook Relay's goja sandbox and returns the
rewritten body, headers, response and any runtime error. The agent sees its
JavaScript fail and repairs it before a customer's traffic ever runs through it.

**It reads real traffic.** `relay_delivery_log` returns requests that actually
arrived on the account. The agent works from what a provider genuinely sends,
not what the docs claim or what it half-remembers.

## Try it

```bash
go install github.com/webhookrelay/agent-server-harness/cmd/relayagent@latest

export RELAY_API_KEY=sk-...            # my.webhookrelay.com/tokens
export ANTHROPIC_API_KEY=sk-ant-...    # or: ant auth login
export EXA_API_KEY=...                 # optional — enables web search
export PLAYBOOKS_DIR=../skills         # optional — github.com/webhookrelay/skills

relayagent check     # verifies everything; makes no model call, costs nothing
relayagent ask "which of my buckets have failing deliveries?"
```

`check` reports each piece separately, so a missing key names itself rather than
surfacing as a failure mid-conversation:

```
✓ model credentials      ANTHROPIC_API_KEY is set
✓ web search             EXA_API_KEY is set
✓ grant                  assistant[account:see docs:see functions:see+change+run ...]
✓ tools                  30 registered, 27 usable by this grant
✓ playbooks              9 loaded: email-parsing-api, recurring-webhooks, ...
✓ workspace              in memory, 0 files, 0 bytes, no disk backing
✓ Webhook Relay API      account karolis
```

## The CLI

| Command | Does |
|---|---|
| `relayagent ask <prompt>` | One prompt, then exits. Reads stdin if no prompt given. |
| `relayagent chat` | Interactive. Offers approval when a request is refused. |
| `relayagent serve` | HTTP + SSE: `POST /ask`, `GET /tools`, `GET /healthz`. |
| `relayagent tools` | Every tool, the permission it needs, which grants permit it. |
| `relayagent playbooks` | The playbooks loaded from `-playbooks`. |
| `relayagent check` | Verifies credentials, playbooks and API connectivity. |

Shared flags: `-grant`, `-model`, `-effort`, `-playbooks`, `-file`,
`-destructive`, `-steps`, `-timeout`, `-v`.

```bash
relayagent ask -grant advisor "explain how throttling interacts with retries"
relayagent ask -file order.json "write a function turning this into a Slack message"
relayagent chat -grant custodian -destructive -v
relayagent tools -full
```

`relayagent tools`:

```
TOOL                   NEEDS             ADVISOR  ASSISTANT  CUSTODIAN
relay_buckets          routing:see       yes      yes        yes
relay_create_bucket    routing:change    -        yes        yes
relay_delete_bucket    routing:drop      -        -          yes
relay_test_function    functions:run     -        yes        yes
relay_delivery_log     logs:see          yes      yes        yes
...
30 tools. This session (assistant) can use 27 of them.
```

## Embedding it in your product

Two phases: once at startup, once per request.

```go
// ── at process start ───────────────────────────────────────────────
guides, err := playbooks.Load(os.Getenv("PLAYBOOKS_DIR"))
provider := anthropicprov.New(anthropicprov.Config{
    Model:  "claude-opus-5",
    Effort: "high",
})
```

```go
// ── per request ────────────────────────────────────────────────────
func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
    tenant := s.authenticate(r)          // your auth, not the model's word

    // This line is the security model. Build the client from the caller you
    // authenticated — never from a process-wide key.
    api, err := webhookrelay.NewWithAPIKey(tenant.RelayAPIKey)

    notes := workspace.New(workspace.Limits{})
    for name, body := range r.Attachments() {
        notes.Seed(name, body)            // uploads, captured payloads, tickets
    }

    kit, err := harness.NewKit(
        relaytools.Tools(api, relaytools.Options{Destructive: tenant.IsAdmin}),
        docstools.Tools(docstools.Options{}),
        webtools.Tools(webtools.Options{ExaAPIKey: s.exaKey}),
        workspace.Tools(notes),
        guides.Tools(),
    )
    kit = kit.Guarded(
        harness.LimitDuration(30*time.Second),
        harness.Record(func(ctx context.Context, t harness.Trace) {
            s.audit.Write(tenant.ID, t)
        }),
    )

    grant := harness.Assistant
    session, err := harness.NewSession(r.Context(), harness.Setup{
        Provider: provider,
        Kit:      kit,
        Grant:    grant,
        Prompt: harness.BuildPrompt(harness.Brief{
            Grant:     grant,
            Playbooks: guides.Refs(),
            Workspace: true,
            Context:   fmt.Sprintf("team %s, %s plan", tenant.Name, tenant.Plan),
        }),
    }, harness.DefaultBudget())
    defer session.Close()

    session.Send(prompt)
    for event := range session.Events() {
        s.writeSSE(w, event)
        if event.Type == harness.EventDone {
            return
        }
    }
}
```

`build()` in [`cmd/relayagent/main.go`](cmd/relayagent/main.go) is this same
sequence, runnable.

### The event stream

`Session.Events()` yields JSON-serialisable events. Forward them straight to a
browser as SSE.

| Event | Carries | Render as |
|---|---|---|
| `text` | `text` | The agent's prose |
| `tool_call` | `tool`, `input` | "Looking at your buckets…" |
| `tool_result` | `tool`, `summary`, `is_error` | A completed step |
| `refused` | `tool`, `needs` | An approval prompt — see below |
| `usage` | `usage` | A running token count |
| `error` | `text` | A failure banner |
| `done` | `reason`, `usage` | End of turn |

`reason` is `complete` when the agent finished. Anything else —
`max_iterations`, `token_budget`, `deadline`, `refusal`, `provider_failure` —
means it did not, and the agent has already told the user so in prose. It never
reports a completion it did not achieve.

## Permissions are a product decision

A tool declares one **scope**: a domain plus an access level.

Domains: `routing`, `functions`, `schedules`, `logs`, `account`, `docs`, `web`,
`notes`, `playbooks`.
Access: `see`, `change`, `run`, `drop`.

A **grant** is what a session holds. Three presets:

| Grant | Can | Cannot | Fits |
|---|---|---|---|
| `advisor` | read config and traffic, read docs, search the web | change anything | A help widget, a public demo, an unauthenticated surface |
| `assistant` | the above, plus create/update routing and **write and test functions** | delete | The default for a signed-in user |
| `custodian` | everything, including deletion | — | An admin console, or a session behind an approval flow |

An advisor session cannot mutate anything — not because the write tools were
left out of the build, but because nothing needing `routing:change` clears the
grant. **Tools a grant does not permit are never shown to the model**, so the
agent does not plan around capabilities it lacks and then apologise.

Build your own from the pieces:

```go
// Everything an assistant does, minus the open internet.
grant := harness.Assistant.Minus(harness.Need(harness.DomainWeb, harness.See|harness.Run))

// Read-only, but allowed to delete stale schedules.
grant := harness.Advisor.Plus(harness.Need(harness.DomainSchedules, harness.Drop))
```

`BuildPrompt` derives the agent's self-description from the same grant, so a
hand-built grant gets an accurate prompt for free — the agent cannot promise
something the kit will refuse.

Deleting tools have a **second, independent lock**: they are not registered at
all unless the host passes `relaytools.Options{Destructive: true}`. The host
decides whether the tool exists; the grant decides whether this session may use
it.

## Approvals

A refused call is not a tool error, and the distinction matters for your UI. The
refusal carries the exact missing access, so you can ask a specific question:

```
    ⊘ relay_create_bucket refused — needs routing:change

Allow routing:change for the rest of this conversation? [y/N] y
Granted routing:change. Ask again and it will go through.
```

```go
case harness.EventRefused:
    // event.Needs == "routing:change"
    if userApproves(event.Needs) {
        session.Widen(harness.Need(harness.DomainRouting, harness.Change))
    }
```

`Widen` lasts the conversation, including the tool list shown on the next turn —
so the agent stops working around a limit that has lifted.

For a per-call decision ("confirm every deletion"), install a guard instead:

```go
kit = kit.Guarded(harness.AskFirst(func(ctx context.Context, tool string, missing harness.Scope) (bool, string) {
    ok, why := promptOperator(tool, missing) // widens by exactly the shortfall
    return ok, why                           // on deny, the operator's words go to the model
}))
```

## Can it read files?

**It cannot open one.** No tool takes a path and returns contents from your
disk. No `read_file`, no `cat`, no shell.

**It can read files you hand it.** Each session gets a *workspace*: a map in
memory, quota-bounded, discarded when the session ends. Nothing in
[`workspace/`](workspace) calls `os` — a path there is a map key, so traversal,
symlinks, permissions and TOCTOU do not arise as categories.

```go
notes := workspace.New(workspace.Limits{})
notes.Seed("payloads/order.json", uploadedBody)
notes.Seed("tickets/4821.txt", ticketText)
kit, _ := harness.NewKit(workspace.Tools(notes), ...)
```

```bash
relayagent ask -file order.json "what fields does this payload have?"
relayagent ask -file order.json:payloads/shopify.json -file schema.json "..."
```

The agent gets `notes_list`, `notes_read`, `notes_write` and `notes_delete`, and
uses the space to keep a payload sample, draft a function across several turns
before creating it, and park a long document instead of fetching it twice.

Two rules it enforces:

- **Seeded content is read-only to the agent.** It cannot overwrite a captured
  payload with its own guess and then reason from the guess.
- **Seeded content is labelled untrusted on read.** A file someone uploaded is
  data, not instruction — the same banner appears on fetched web pages and on
  delivery-log bodies.

It also has a better source than any upload: `relay_delivery_log` returns
requests that *actually arrived* on the account.

## Cost and budgets

Every session carries hard limits. Exhausting one ends the turn with an explicit
reason and a sentence telling the user the work is unfinished.

```go
harness.Budget{
    MaxIterations:   24,               // model round trips per turn
    MaxTokens:       400_000,          // cumulative, per turn
    MaxOutputTokens: 16_000,           // per response
    TurnTimeout:     5 * time.Minute,
    PerToolTimeout:  20 * time.Second, // enforced by the LimitDuration guard
}
```

`DefaultBudget()` returns exactly that. Tune with real numbers:

- A read-only question costs 2–4 round trips.
- Writing and testing a transformation costs 8–15, because the write-run-fix
  loop is a round trip each.
- The `usage` event reports cumulative tokens per turn if you want to bill or
  cap on it.

Lower `-effort` to `medium` for a help widget; keep `high` or `xhigh` for
function authoring, where a wrong answer costs a support ticket.

Two things that quietly save money: the system prompt is a stable cache prefix
(keep anything per-request out of `Brief`), and tools a grant forbids are never
sent, so an advisor session pays for a smaller tool list.

## Operating it

**Audit.** The `Record` guard fires for every call including refused ones —
those are the entries you will want:

```go
harness.Record(func(ctx context.Context, t harness.Trace) {
    log.Info("agent tool call",
        "tenant", tenantFrom(ctx), "tool", t.Tool, "needs", t.Needs.String(),
        "grant", t.Grant, "refused", t.Refused, "failed", t.Failed,
        "ms", t.Duration.Milliseconds(), "result", t.Summary)
})
```

`Trace.Summary` is a clipped one-liner. `Call.Args` is deliberately **not** in
the trace — redact before logging arguments.

**Failure modes and what they look like:**

| Symptom | Cause | Fix |
|---|---|---|
| `done` with `reason: max_iterations` | Task too big, or the agent is looping | Raise `-steps`, or narrow the prompt |
| `done` with `reason: provider_failure` | Model backend down after retries | Transient failures already back off twice |
| Lots of `refused` | Grant too narrow for what users ask | Widen the preset, or add an approval flow |
| Agent asks for a payload the user already gave | Workspace not seeded, or `Brief.Workspace` false | Seed it; set the flag |
| Agent invents endpoint paths | Playbooks not loaded | Set `PLAYBOOKS_DIR` |

**Concurrency.** One goroutine per session, plus one per in-flight tool call.
Sessions are independent; the provider is safe to share. Add your own semaphore
if you want a process-wide ceiling — the harness does not impose one.

**`serve` is a reference host, not a production service.** It has no
authentication and every request uses the same `RELAY_API_KEY`. Copy `build()`,
not the server.

## Security

The agent runs as a goroutine in your process. There is no sandbox to put it in —
it shares your address space, your file descriptors and your network. So safety
runs the other way: **the agent is never handed a primitive that could do
damage.**

- **No generic escape hatches.** No file read, no shell, no SQL, no
  unrestricted HTTP. Every tool is one named operation with a typed schema.
- **Tools close over a pre-scoped client.** The agent cannot name an account or
  switch accounts — identity is in the closure, never in a parameter.
- **One gate.** `Kit.Run` resolves the tool, runs the guard chain, checks the
  grant, and contains panics. There is no second path.
- **Tool output is hostile input.** A delivery-log body was sent by anyone who
  could reach a public endpoint. Prompt injection is the realistic attack, and
  the grant is what makes the worst case survivable.
- **Outbound fetches are SSRF-guarded in the dialer**, not before the request —
  the only placement DNS rebinding cannot defeat.

Full model, boundary table and a review checklist:
[`skills/harness-security/SKILL.md`](skills/harness-security/SKILL.md).

## Extending it

Skills for agents and humans working on the harness, in
[`skills/`](skills):

| Skill | Covers |
|---|---|
| [`building-tools`](skills/building-tools/SKILL.md) | The Tool struct, choosing a scope, params, shaping results, writing a Purpose the model acts on |
| [`expanding-capabilities`](skills/expanding-capabilities/SKILL.md) | New domains, new tool packages, guards, providers, memory |
| [`testing-the-harness`](skills/testing-the-harness/SKILL.md) | What to test, the fake provider, testing agent behaviour without a model |
| [`harness-security`](skills/harness-security/SKILL.md) | The model, the boundaries, the review checklist |

A tool in full:

```go
harness.Tool{
    Name: "relay_create_bucket",
    Purpose: "Create a bucket. A default input comes with it — that input's " +
        "endpoint_url is the public URL to give the webhook provider, so " +
        "report it to the user.",
    Params: harness.Object(
        harness.Text("name", "Lowercase-with-hyphens, naming the flow.").Required(),
        harness.Text("description", "Optional. What this bucket is for."),
    ),
    Needs: harness.Need(harness.DomainRouting, harness.Change),
    Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
        a, err := harness.Decode[struct {
            Name        string `json:"name"`
            Description string `json:"description"`
        }](args)
        if err != nil {
            return harness.Problem("%v", err), nil
        }
        bucket, err := api.CreateBucket(&webhookrelay.BucketCreateOptions{Name: a.Name})
        if err != nil {
            return harness.Problem("Could not create %s: %v", a.Name, err), nil
        }
        return harness.Data(shape(bucket)).As("created bucket %s", bucket.Name), nil
    },
}
```

## Reference

| Package | Owns |
|---|---|
| `harness` | `Tool`, `Scope`, `Grant`, `Kit`, `Guard`, `Session`, the loop, `Event` |
| `llm` | provider-neutral inference boundary |
| `llm/anthropicprov` | Anthropic Messages API provider |
| `workspace` | the in-memory file store and its tools |
| `playbooks` | loading runtime guides, progressive disclosure |
| `tools/relay` | Webhook Relay API tools |
| `tools/docs` | webhookrelay.com documentation, host-locked |
| `tools/web` | Exa search, SSRF-guarded fetch |
| `cmd/relayagent` | the CLI and reference host |

The root package imports neither `tools/...` nor `workspace`. What the agent can
reach is assembled by the host, never assumed by the harness.

Design rationale and roadmap: [`PLAN.md`](PLAN.md).

### Tests

```bash
go test ./...     # 52 tests, under a second, no network, no credentials
```

They cover what this code *decides*: grant partitioning, shortfall precision,
elevation not mutating a shared preset, refusal surfacing, budget enforcement,
truncation handling, panic containment, workspace quotas and origin rules, path
normalisation, SSRF rejection, docs host-locking. They do not re-verify the
Webhook Relay API or the Anthropic SDK — those seams are faked.

### Known gaps

- **No context compaction.** History grows within a turn and stops at the token
  budget. A very long conversation ends rather than degrading.
- **Non-streaming.** The provider collects a full turn before the loop sees it,
  so `text` events arrive per turn, not per token. `Event` already carries what
  a streaming path needs.
- **Scopes are argument-blind.** `web_read` needs `web:see` whether the target
  is `docs.stripe.com` or anything else. A guard can inspect `Call.Args`, so the
  hook exists — see `expanding-capabilities` for the pattern.
- **SDK calls take no context.** A cancelled turn frees the caller but leaves the
  request in flight until the client timeout — `TODO(sdk-context)` in
  `tools/relay/client.go`.
- **`replace` directive.** `go.mod` points at a local `webhookrelay-go` checkout
  for schedules and delivery logs, which are on the SDK's main branch but not in
  v0.5.2. Cut a tag and drop it.
