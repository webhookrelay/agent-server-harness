# Webhook Relay Agent

**An agent that runs inside your Go backend and drives Webhook Relay for your
customers.** It creates buckets and routing, writes and tests transformation
functions, diagnoses failing deliveries, and explains what it did — in plain
language, over a permission model you control.

It is a library. It runs as a goroutine in your process. It has **no shell**,
and — unless you opt in — no filesystem and no in-process code execution: the
file tools wrap a filesystem you construct (in-memory, jailed, or read-only),
and code mode's goja interpreter can reach nothing but the agent's own tool
kit.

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
[How it works](#how-it-works) ·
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
| *"Compare the auth and retry docs for these three providers."* | Delegates the independent sites to bounded read-only child sessions, then synthesizes their sourced reports |
| *"Delete the old staging bucket."* | Says it isn't allowed to delete, and exactly what to remove — unless you granted that |

Two things make this more than a chat wrapper:

**It tests its own code.** `relay_test_function` executes a transformation
against a synthetic request in Webhook Relay's goja sandbox and returns the
rewritten body, headers, response and any runtime error. The agent sees its
JavaScript fail and repairs it before a customer's traffic ever runs through it.

**It reads real traffic.** `relay_delivery_log` returns requests that actually
arrived on the account. The agent works from what a provider genuinely sends,
not what the docs claim or what it half-remembers.

## How it works

![Agent runtime workflow: every direct and code-mode tool call crosses Kit.Run, guards, and the grant check](docs/diagrams/agent-workflow.svg)

The host authenticates the tenant and constructs the capabilities the session
may reach. The session alternates between inference and tool execution within
hard budgets. A normal tool call goes straight to `Kit.Run`; `code_execute`
lets the model orchestrate several synchronous calls in one JavaScript program,
but each nested call re-enters the same `Kit.Run` path. Code mode changes the
calling convention, not the authority.

## Try it

```bash
go install github.com/webhookrelay/agent-server-harness/cmd/relayagent@latest

export RELAY_KEY=... RELAY_SECRET=...  # my.webhookrelay.com/tokens
export ANTHROPIC_API_KEY=sk-ant-...    # or: ant auth login
export EXA_API_KEY=...                 # optional — enables web search
export PLAYBOOKS_DIR=../skills         # optional — github.com/webhookrelay/skills

relayagent check     # verifies everything; makes no model call, costs nothing
relayagent ask "which of my buckets have failing deliveries?"
relayagent chat -db relay.db           # a conversation that survives a restart
```

Any OpenAI-compatible endpoint works instead of Anthropic — a local or
self-hosted model needs no code change, just a base URL:

```bash
relayagent chat -base-url http://10.0.0.4/v1 -model qwen3.8-flash-next
```

The agent, its Webhook Relay tools and this CLI all live in
[`examples/whr-agent`](examples/whr-agent/); `cmd/relayagent` is four lines
calling into it.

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
| `relayagent serve` | HTTP + SSE: `POST /ask`, active-session `/cancel` and `/steer`, `GET /tools`, `GET /healthz`. |
| `relayagent tools` | Every tool, the permission it needs, which grants permit it. |
| `relayagent playbooks` | The playbooks loaded from `-playbooks`. |
| `relayagent check` | Verifies credentials, playbooks and API connectivity. |

Shared flags: `-grant`, `-model`, `-effort`, `-playbooks`, `-file`,
`-identity`, `-destructive`, `-steps`, `-timeout`, `-context-window`, `-v`.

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
    Model:         "claude-opus-5",
    Effort:        "high",
    ContextTokens: 200_000, // lets Session derive its compaction policy
})
knowledge, err := knowledgetools.New(knowledgetools.Options{
    Sources: []knowledgetools.Source{{
        Name: "webhookrelay", IndexURL: "https://webhookrelay.com/llms.txt",
    }},
}) // keep this object: its bounded HTTP cache is shared by later requests

identity, err := os.ReadFile("identity.md") // trusted host config, read once
sessions, err := sessionstore.New(db)       // your existing tenant-safe *gorm.DB
embedder, err := memory.NewOpenAIEmbedder(memory.OpenAIEmbedderConfig{
    BaseURL: embeddingBaseURL, APIKey: embeddingKey, Model: embeddingModel,
})
memories, err := memory.New(db, embedder)
```

Completed conversations can be reviewed without putting analysis on the live
turn path. Deterministic inspection catches incomplete turns, unresolved tool
failures or refusals, unchanged retries and missing wrap-ups. An optional second model can
then assess semantic issues such as unsupported claims or wasteful sequencing:

```go
transcript, found, err := sessions.Transcript(ctx, conversationID, 200)
quick := sessionreview.Inspect(transcript)
_, err = sessions.SaveReview(ctx, conversationID, quick)

semantic, err := sessionreview.ModelReview(ctx, reviewProvider, transcript,
    sessionreview.ModelOptions{
        Redact: redactDeploymentSecrets,
        Criteria: []string{"correctness", "efficient function testing"},
    })
_, err = sessions.SaveReview(ctx, conversationID, semantic)

// Cross-session analysis always receives an explicit authorized set; an empty
// set is rejected rather than silently searching every tenant.
stats, err := sessions.FindingStats(ctx, authorizedConversationIDs,
    sessionstore.FindingQuery{HeuristicsOnly: true})
```

`conversationID` must already be authorized for the tenant, just as it is when
resuming history. The reviewer receives no tools. Its heuristics are stored as
candidates with transcript evidence; nothing promotes them into a runtime
prompt automatically. This keeps transcript mining off the latency-sensitive
request path and leaves the policy decision with a human or host-controlled
process.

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

    // Tenant identity is captured here, never accepted as a tool argument.
    memoryTools, err := memories.Tools(tenant.ID, memory.Options{
        Destructive: tenant.IsAdmin,
    })
    conversationID := s.authorizeConversation(tenant.ID, r.PathValue("conversation"))
    history, _, err := sessions.History(r.Context(), conversationID)

    baseKit, err := harness.NewKit(
        relaytools.Tools(api, relaytools.Options{Destructive: tenant.IsAdmin}),
        docstools.Tools(docstools.Options{}),
        knowledge.Tools(),
        memoryTools,
        webtools.Tools(webtools.Options{ExaAPIKey: s.exaKey}),
        workspace.Tools(notes),
        guides.Tools(),
    )
    spill := workspace.NewOutputSpill(notes)
    guards := []harness.Guard{
        harness.LimitDuration(2*time.Minute),
        harness.LimitOutput(48<<10, spill.Save),
        harness.Record(func(ctx context.Context, t harness.Trace) {
            s.audit.Write(tenant.ID, t)
        }),
    }
    baseKit = baseKit.Guarded(guards...)

    children, err := subagents.New(subagents.Config{
        Provider: provider,
        Kit:      baseKit, // deliberately excludes delegate_research
        Ceiling:  subagents.DefaultResearchGrant,
        Prompt: func(childGrant harness.Grant) string {
            return harness.BuildPrompt(harness.Brief{
                Grant: childGrant, Playbooks: guides.Refs(),
                Identity: string(identity), Extra: subagents.ChildPrompt,
            })
        },
        Budget: harness.Budget{
            MaxIterations: 8, MaxTokens: 100_000,
            TurnTimeout: 2 * time.Minute,
        },
        Compact: &harness.CompactPolicy{ContextTokens: 200_000},
    })
    kit, err := harness.NewKit(baseKit.Tools(), children.Tools())
    kit = kit.Guarded(guards...)

    grant := harness.Assistant
    recorder := sessions.Recorder(conversationID)
    session, err := harness.NewSession(r.Context(), harness.Setup{
        Provider: provider,
        Kit:      kit,
        Grant:    grant,
        SessionID: conversationID,
        History:   history,
        Admissions: sessions.Admissions(conversationID),
        OnCheckpoint: sessions.Checkpoint(conversationID),
        OnInference:  recorder.Inference,
        OnTurn:       recorder.Hook(),
        Prompt: harness.BuildPrompt(harness.Brief{
            Grant:     grant,
            Playbooks: guides.Refs(),
            Workspace: true,
            Identity:  string(identity),
            Context:   fmt.Sprintf("team %s, %s plan", tenant.Name, tenant.Plan),
        }),
    }, harness.DefaultBudget())
    defer session.Close()

    // The request/job id is the idempotency key and the durable turn id.
    _, err = session.Submit(harness.Prompt{ID: requestID, Text: prompt})
    for event := range session.Events() {
        s.writeSSE(w, event)
        if event.Type == harness.EventDone {
            return
        }
    }
}
```

Three seams exist for a backend whose shape differs from the example above:

- `sessionstore.Attach(db)` with `sessionstore.Models()` for a host that owns
  its schema. One process migrates every table, the API replicas attach; `New`
  keeps automigrating for hosts without a migrator.
- `playbooks.LoadFS(fsys)` for playbooks shipped inside the binary with
  `go:embed`, since a container image has no `../skills` checkout to point at.
- `harness.Schema(raw)` for tools bridged from a system that already describes
  them — an MCP server's `tools/list`, say. The JSON Schema goes to the model
  verbatim and `Fields()` reads the properties back out for help output.

`Admissions` persists a prompt as `accepted` before `Submit` returns, changes it
to `running` when the session begins, and settles it with the turn outcome.
Submitting the same id and text is a no-op; reusing the id for different text is
rejected. After restart, accepted prompts are queued and running prompts resume
from checkpointed history without appending the user's request again.

`FinishCheck` lets the host look at a turn just before it ends — for example,
resources the agent created during the turn and never removed. It receives
the turn's messages (rebuilt from the checkpoint on a resumed turn), so the
host can derive the check from the transcript rather than in-memory state. A non-empty
notice is appended once (prefixed with `HostNoticePrefix`; hide those messages
with `IsHostNotice` when rendering history) and the model keeps its tools to
act on it.

`OnCheckpoint` saves the opening user message, every assistant turn, and every
completed tool result before the loop moves on. If the process exits halfway
through a sequential tool batch, the first missing result is marked **outcome
unknown** and later missing calls are marked **not run**. That distinction
prevents a resumed agent from blindly replaying a mutation whose response was
lost. Provider-supplied `ModelInfo.ContextTokens` enables the same balanced
compaction policy without a separate model-name catalog.

![Durable session workflow: idempotent admission, checkpoint recovery, correlated telemetry, and offline findings](docs/diagrams/durable-session-workflow.svg)

`delegate_research` accepts two to four independent assignments and runs their
child sessions concurrently. Each child receives only the intersection of the
parent's effective grant and the host's research ceiling, reduced again to
read access plus guarded web execution. It cannot change account state, spawn
another child, or escape a parent denial—even if an approval guard tries to
widen a child call. Parent cancellation reaches every child, and the ordered
result retains completed sibling reports for the next human steer. The model
cost ceiling is explicit: `MaxTasks × child Budget.MaxTokens`. Its result
includes wall-clock `duration_ms` for the batch and each child plus per-child
usage, so a host can compare the parallel critical path with the sum of child
work. `Config.OnTaskComplete` provides safe per-child progress telemetry; it
may run concurrently and a callback panic cannot fail the research batch, and
`Config.OnInference` forwards each child's provider attempts—with their cache
attribution—into the host's metrics.

Children are visible and stoppable individually. Each assignment registers with
the parent session before it queues for a concurrency slot, so the client sees
it immediately: `EventChildStart` announces it under the tool call that spawned
it, the child's own tool calls, prose and refusals arrive on the same ordered
stream tagged with `Event.Child`, and `EventChildDone` closes it with a stop
cause and token totals including cache reads. `session.Children()` is the
equivalent snapshot for a client that attaches mid-turn. Any event carrying
`Child` is a sub-agent's work, not the parent's.

## Specialists: N entry points, not N×M tools

A specialist is a named sub-agent the parent calls as a single tool. It hides a
focused system prompt and its own kit; the parent gets a written report, never
the child's transcript. As a product grows capabilities, the parent's tool list
stays the length of the specialist list, and each specialist's context stays on
one job.

```go
authoring, err := specialists.New(specialists.Config{
    Provider: provider,
    Specialists: []specialists.Specialist{{
        Name:    "author_function",
        Purpose: "Write, test and save a Webhook Relay transformation function.",
        // The one scope that gates advertising it: a session that cannot change
        // functions is never offered the entry point.
        Needs:   harness.Need(harness.DomainFunctions, harness.Change),
        Ceiling: harness.NewGrant("authoring",
            harness.Need(harness.DomainFunctions, harness.See|harness.Change|harness.Run),
            harness.Need(harness.DomainDocs, harness.See),
        ),
        Kit:    functionKit, // host-assembled; contains no delegation tools
        Prompt: func(g harness.Grant) string { return harness.BuildPrompt(...) },
    }},
})
kit, _ := harness.NewKit(baseKit.Tools(), authoring.Tools())
```

The authority story does not move. A specialist's effective grant is
`Ceiling ∩ the parent call's grant`, minus the `agents` domain — so a parent
denial always wins, a specialist can never be a privilege escalation, and it
cannot delegate again. The group re-applies that intersection as an innermost
guard on every call the child makes, so an approval guard that widens a call
cannot widen its way past the host's ceiling. Unlike the read-only research
children in `subagents`, a specialist *may* mutate when both its ceiling and the
parent's grant allow it — authoring a function has to write.

Each run registers as a child of the parent session, so it appears on the event
stream, shows up in `session.Children()`, and can be stopped on its own with
`session.CancelChild(id)`.

## Multimodal input

A user message can carry images. `session.SendWith(text, attachments...)` is the
interactive form; `Prompt.Attachments` is the durable one.

```go
shot := llm.Attachment{MediaType: "image/png", Data: png, Name: "delivery.png"}
_ = session.SendWith("why did this delivery fail?", shot)
```

Attachments carry **bytes, never a URL**, and that is a security decision rather
than a simplification: a URL would be fetched by the model provider, from its
network, outside the harness's dialer and therefore outside the SSRF check that
dialer exists to enforce. A host holding a URL fetches it through its own
guarded path and attaches what came back.

`llm.SupportedMediaTypes` is an allowlist (`image/jpeg`, `png`, `gif`, `webp`)
rather than a pass-through, because a media type a provider does not understand
is dropped silently — and an agent answering confidently about an image it never
received is exactly the failure this harness exists to prevent. An unsupported
or oversized attachment is rejected at `Submit`, before the prompt is durably
admitted, so recovery cannot replay it into the same failure. Both providers put
images before the text on the wire; the Anthropic path emits base64 image blocks
and the OpenAI path a content-parts array, while a text-only turn keeps the
plain-string wire form so the cached prefix stays byte-identical.

`sessionstore` persists attachment bytes with the history and with the admitted
prompt. That makes rows large, deliberately: a resumed conversation that
silently lost its images would leave the agent reasoning about something it can
no longer see.

Keep live sessions in your authenticated conversation registry to expose human
control. `session.CancelTurn()` interrupts the current model/tool context while
preserving completed results, and takes every running child with it.
`session.CancelChild(id)` stops one sub-agent without ending the turn: it
unwinds gracefully, keeps the tool results it already recorded, and returns a
partial report flagged `stopped_by_user`, which the parent agent is told to
treat as a human instruction rather than a failure to retry—so it decides
whether to continue with the remaining evidence or come back to you.
`session.Steer("use what is already done, but …")` cancels and queues the
replacement instruction on that same conversation. A typical HTTP host maps
those to `POST /conversations/{id}/cancel`,
`DELETE /conversations/{id}/children/{child}` and
`POST /conversations/{id}/steer`; authorization for the conversation ID must
come from the caller, just like the Relay client.

### Identity and product knowledge

`Brief.Identity` is the host-owned equivalent of `identity.md` or `soul.md`.
It is trusted system-prompt content, so load it at process startup and never
put uploads or model-authored text in it. For example:

```md
# Role
You are Webhook Relay's product agent. Be direct and operationally precise.

# Canonical knowledge
Product documentation starts at https://webhookrelay.com/llms.txt.
Use the `webhookrelay` source with `knowledge_index`, then copy an exact page
URL into `knowledge_read`. Link only to pages you actually read.
```

The older `docs_read` tool already supports the simple Webhook Relay flow:
read `/llms.txt`, then read one of its markdown paths. `tools/knowledge` is the
reusable form for an embedding host: it accepts host-declared catalog roots,
caches indexes and pages across requests (with conditional refresh), and only
fetches exact same-origin links present in the current catalog. It is not an
unrestricted HTTP GET primitive. Pages are read as markdown or plain text
only: for a listed page URL such as `/docs/guide/`, it first tries the `.md`
sibling (`/docs/guide.md`) on the same origin, falls back to the listed URL,
and refuses HTML rather than handing a rendered page to the model.

`build()` in [`cmd/relayagent/main.go`](cmd/relayagent/main.go) is the runnable
single-tenant reference for kit assembly, cached knowledge, output spilling and
compaction. The backend example above adds tenant-scoped persistence and memory.

### The event stream

`Session.Events()` yields JSON-serialisable events. Forward them straight to a
browser as SSE.

| Event | Carries | Render as |
|---|---|---|
| `text` | `text` | The agent's prose |
| `text_delta` | `text` | An incremental streamed prose fragment |
| `tool_call` | `tool`, `input` | "Looking at your buckets…" |
| `tool_result` | `tool`, `summary`, `is_error` | A completed step |
| `refused` | `tool`, `needs` | An approval prompt — see below |
| `usage` | `usage` | A running token count |
| `compaction` | `text`, `summary` | Older work was summarized; the turn continues |
| `error` | `text` | A failure banner |
| `done` | `reason`, `usage` | End of turn |

`reason` is `complete` when the agent finished. Anything else —
`max_iterations`, `token_budget`, `deadline`, `canceled`, `refusal`,
`provider_failure`, `context_overflow`, `persistence_failure` — means it did
not, and the agent has already told the user so in prose. It never reports a
completion it did not achieve.

## Permissions are a product decision

A tool declares one **scope**: a domain plus an access level.

Domains: `routing`, `functions`, `schedules`, `logs`, `account`, `docs`, `web`,
`notes`, `playbooks`, `knowledge`, `memory`, `agents`.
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
    MaxTokens:       400_000,          // cumulative effective tokens per turn (cache reads count at 10%)
    MaxOutputTokens: 16_000,           // per response
    TurnTimeout:     5 * time.Minute,
    PerToolTimeout:  20 * time.Second, // enforced by the LimitDuration guard
}
```

`DefaultBudget()` returns exactly that. Tune with real numbers:

- A read-only question costs 2–4 round trips.
- Writing and testing a transformation costs 8–15, because the write-run-fix
  loop is a round trip each.
- The `usage` event reports cumulative tokens, model calls, provider latency,
  streamed TTFT and post-first-token output throughput per turn.

Reasoning effort is a model-specific quality and latency control, not a
universal quality scale. Start from a measured workload: the qwen3.8-flash-next
eval endpoint was solid at `low` for the routing-and-function scenario, while
`none` was faster when warm but failed one of three isolated concurrent trials.
Do not adopt a lower effort from a single successful transcript.

Two things that quietly save money: the system prompt is a stable cache prefix
(keep anything per-request out of `Brief`), and tools a grant forbids are never
sent, so an advisor session pays for a smaller tool list. `Session` fingerprints
the exact system-prompt-and-tools prefix for `prompt_cache_key`; identical hosts
and grants therefore share cache routing across conversations instead of
fragmenting it by conversation ID. The provider still exact-matches content —
the fingerprint is affinity, not a response cache. Track uncached input tokens
beside the hit ratio: removing a round trip can lower the percentage while
still reducing the absolute prompt work, latency and cost.

Every successful `InferenceTrace` also records the content-free prefix hash,
expected reusable tokens, attributed miss tokens, idle time, prefix/provider
changes and an estimated miss cost when provider pricing is configured. The
first request is `cold_start`; a never-seen system-and-tools hash is
`new_prefix`; later requests are classified `cache_hit` or `cache_miss` with a
1,024-token noise allowance. No prompt or response content enters these rows.

![Prompt cache workflow: a stable shared prefix branches into conversation-specific histories](docs/diagrams/prompt-cache-workflow.svg)

### Measured optimization result

One manually inspected `tradingview-discord` trial on qwen3.8-flash-next moved
from the initial loop to the optimized `low`-effort loop as follows. These are
wall-clock observations from the lab, not service-level guarantees:

| Run | Model calls | Agent time | Provider time | Cache hit | Uncached input |
|---|---:|---:|---:|---:|---:|
| Initial transcript | 8 | 82.2s | 78.0s | 80.4% | 13,541 tokens |
| Optimized, warmed | 5 | 16.0s | 15.3s | 89.6% | 3,428 tokens |
| Optimized + 256 reasoning tokens, warmed smoke | 4 | 13.1s | 12.4s | 88.8% | 2,886 tokens |

The optimized warmed run cut agent time by about 80% and uncached input by 75%.
The 256-token cap was faster again, but it is still a one-trial smoke result.
Validate it across at least three trials and several authoring scenarios before
making it a default.

Cache locality depends on provider scheduling as well as prompt construction.
Warmed sequential trials reached 93–95%; three concurrent branching histories
fell to 67–82%. Use a >90% after-first hit rate as a warmed-workload target, not
as a promise for cold or concurrent traffic. Always read it with uncached input
tokens, model calls, TTFT, throughput and task success.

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
the trace — redact before logging arguments. `TurnID`, `CallID`, `Iteration`
and provider `RequestID` connect session events, inference attempts and tool
rows without becoming high-cardinality Prometheus labels.

**Model latency.** The harness measures every provider attempt, including
failed attempts that are retried. Streaming providers mark their first text,
reasoning or tool-call token, so TTFT also covers tool-only agent turns. Total
latency, TTFT and output tokens/sec are available on `InferenceTrace`, in turn
`UsageTotals`, and through Prometheus:

- `agent_model_calls_total{provider,outcome}`
- `agent_model_call_duration_seconds{provider}`
- `agent_model_ttft_seconds{provider}`
- `agent_model_output_tokens_per_second{provider}`

For durable telemetry, use one `sessionstore.Recorder` per session as in the
embedding example. It buffers inference samples and writes them in the existing
end-of-turn transaction, avoiding a database write between a model response and
its tool calls. `sessions.Inferences(ctx, conversationID, 500)` returns recent
samples; the session header holds aggregate sums for dashboard queries. TTFT is
absent for non-streaming calls rather than being reported as zero. The same rows
carry cache-miss attribution, so a dashboard can separate cold/new-prefix work
from a genuine miss on a previously reusable prefix.

![Evaluation and observability workflow: model-in-the-loop grading and runtime telemetry share the same measurement seam](docs/diagrams/eval-observability-workflow.svg)

The eval path calls a real model against an in-memory fake Relay account. It
grades end state before trace and answer, records efficiency checks, and keeps
the model judge optional. Runtime hooks expose the same provider measurements
to Prometheus and `sessionstore`; completed transcripts can then be inspected
offline by `sessionreview`. Review findings remain evidence-backed candidates
until a human or host policy promotes them—nothing edits the runtime prompt
automatically.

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
authentication and every request uses the same account credentials. Copy
`whragent.New`, not the server.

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
| `llm/openaiprov` | OpenAI-compatible provider, including streamed latency and cache telemetry |
| `workspace` | the in-memory file store, tools, and oversized-output spill manifests |
| `memory` | tenant-scoped persistent facts/goals and semantic retrieval |
| `subagents` | bounded concurrent child sessions behind the `agents:run` grant |
| `specialists` | named sub-agents: one tool each, hiding a focused prompt and its own kit |
| `playbooks` | loading runtime guides, progressive disclosure |
| `observe` | Prometheus collectors and structured logging bridges |
| `sessionstore` | resumable histories, inference telemetry, tool analytics and transcript reviews |
| `sessionreview` | deterministic and optional tool-less model transcript review |
| `evalkit`, `evals` | generic eval engine and Webhook Relay's in-memory eval environment |
| `tools/codemode` | opt-in synchronous JavaScript orchestration over `Kit.Run` |
| `tools/knowledge` | cached host-declared llms.txt catalogs and authorized child pages |
| `tools/web` | Exa search, SSRF-guarded fetch |
| `tools/wait` | a bounded `wait` tool so the agent can pause and look again (opt-in `clock:run`) |
| `examples/whr-agent` | the Webhook Relay agent: assembly, its `relay` and `docs` tool groups, SQLite-backed resumable conversations, and the `relayagent` CLI |
| `cmd/relayagent` | four lines calling `examples/whr-agent/cli` |

The root package imports neither `tools/...` nor `workspace`. What the agent can
reach is assembled by the host, never assumed by the harness.

Design rationale and roadmap: [`PLAN.md`](PLAN.md).

### Tests

```bash
go test ./...     # deterministic; no network or credentials
```

They cover what this code *decides*: grant partitioning, shortfall precision,
elevation not mutating a shared preset, refusal surfacing, budget enforcement,
truncation handling, panic containment, workspace quotas and origin rules, path
normalisation, SSRF rejection, docs host-locking. They do not re-verify the
Webhook Relay API or the Anthropic SDK — those seams are faked.

### Known gaps

- **Compaction needs an accurate window.** It is enabled only when the host
  supplies `CompactPolicy.ContextTokens`; one overflow is recovered after a
  forced compaction, while a second ends honestly.
- **Scopes are argument-blind.** `web_read` needs `web:see` whether the target
  is `docs.stripe.com` or anything else. A guard can inspect `Call.Args`, so the
  hook exists — see `expanding-capabilities` for the pattern.
- **The fixed `docs_read` path is not cached.** Use `tools/knowledge` for a
  shared cached `llms.txt` catalog; the product-locked docs tool still fetches
  directly.
