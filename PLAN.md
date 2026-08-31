# Webhook Relay Agent Harness — Plan

An embeddable Go agent that runs **inside the Webhook Relay backend process**,
as a goroutine, with no filesystem and no shell. It exists so the product can
offer customers an agent that actually drives Webhook Relay: create buckets and
routing, author and test transformation functions, diagnose deliveries that are
failing, read the docs, research third-party providers, and explain what it did.

Status: **Phase 1 complete** — see `## Phases`.

---

## 1. The job

A customer says *"take Shopify order webhooks and post a formatted card to our
Slack, but drop test orders"*. The agent should be able to:

1. Recall how Webhook Relay models that — bucket → input → output → function.
2. Find out what a Shopify order webhook actually contains. Preferably from the
   account's own delivery log; failing that, from the web.
3. Write the JavaScript, **run it against a real-looking request**, read the
   output, and fix what is wrong.
4. Create the bucket, input and output, and attach the function.
5. Hand back the endpoint URL and a plain-English summary.

Every step is an API call, a document fetch, or a lookup. None of it needs a
filesystem, a shell, or a container. That is the premise the whole design rests
on.

## 2. Non-goals

- **Not a coding agent.** No repo, no worktree, no commits, no patch tool.
- **Not a CLI product.** The deliverable is a library; `cmd/relayagent` is the
  reference host and a way to drive it.
- **Not multi-machine.** One goroutine per session, in the backend process.
- **No arbitrary in-process code execution.** Transformation JavaScript runs in
  Webhook Relay's own goja sandbox via the Functions API. The opt-in code-mode
  carve-out is a synchronous goja interpreter with only the assembled kit
  bound into it: no shell, filesystem, network primitive or ambient host API,
  and every nested call still passes through `Kit.Run`.

## 3. Security: capability injection, not sandboxing

Inside a goroutine there is no sandbox. It shares the process address space,
its file descriptors, its network, and it can panic the process. The OS-level
isolation the desktop coding agents lean on is unavailable and would not help.

So the safety property comes from the other direction: **the agent is never
handed a primitive that could do damage.**

Five rules, binding on all tool code:

1. **No generic escape hatches.** No file read, no shell, no SQL, no
   unrestricted HTTP. Every tool is one named business operation with a typed
   parameter list. The moment a general-purpose primitive exists, the model has
   the whole backend.
2. **Tools are constructed pre-scoped.** A tool closes over an already
   authenticated, tenant-bound client. It holds no account identifier it could
   be argued out of, because identity is in the closure, not the arguments.
3. **Re-authorise inside the tool.** Closure scoping is layer one. The model
   will hallucinate identifiers; a tool taking a bucket reference still resolves
   it against the caller's account before acting.
4. **Tool output is hostile input.** A delivery-log body, a fetched page, an
   uploaded file — all of it lands in the prompt. Prompt injection is the
   realistic attack here, not filesystem escape. One consistent untrusted banner
   is applied at every point of entry, and the system prompt says the rule once.
5. **Reads run free; changes are scoped.** Every mutation needs access the grant
   must hold, and a refusal names exactly what was missing so a human can decide.

Plus the operational floor: per-turn deadline, iteration cap, token ceiling,
per-call timeout guard, and `recover()` on both the session goroutine and every
tool invocation.

## 4. Architecture

![Agent runtime workflow: every direct and code-mode tool call crosses Kit.Run, guards, and the grant check](docs/diagrams/agent-workflow.svg)

```
   your Go backend (handler, worker, whatever)
        │  harness.NewSession(ctx, setup, budget)
        ▼
   ┌──────────────────────────────────────────────┐
   │ Session — one goroutine, in/out channels     │  session.go
   │  budgets · cancellation · panic recovery     │
   │  Widen() applies an approval mid-conversation│
   ├──────────────────────────────────────────────┤
   │ Loop — infer → run calls → append → repeat   │  session.go
   │  stop-reason handling · event emission       │
   ├──────────────────────────────────────────────┤
   │ Kit.Run — resolve, guard chain, grant check  │  kit.go
   │  LimitDuration · Record · AskFirst · yours   │
   ├───────────┬───────────┬──────────┬───────────┤
   │ relay     │ docs      │ web      │ workspace │
   │ (SDK)     │(host-lock)│(SSRF-gd) │(in-memory)│
   └───────────┴───────────┴──────────┴───────────┘
```

| Package | Owns |
|---|---|
| `harness` (root) | `Tool`, `Scope`, `Grant`, `Kit`, `Guard`, `Session`, the loop, `Event` |
| `llm` | provider-neutral inference boundary |
| `llm/anthropicprov` | Anthropic Messages API implementation |
| `llm/openaiprov` | OpenAI-compatible implementation and provider telemetry |
| `workspace` | the in-memory file store, tools, and oversized-output spilling |
| `memory` | tenant-scoped persistent facts/goals and semantic retrieval |
| `subagents` | bounded concurrent research sessions with inherited denials |
| `playbooks` | loading runtime guides, progressive disclosure |
| `observe` | Prometheus provider/tool/turn metrics and logging bridges |
| `sessionstore` | durable histories, inference telemetry, tool analytics and reviews |
| `sessionreview` | offline transcript findings and heuristic candidates |
| `evalkit` | product-neutral scenario execution, grading and reports |
| `tools/codemode` | opt-in synchronous orchestration over the same `Kit.Run` path |
| `tools/knowledge` | cached host-authorized llms.txt catalogs and child pages |
| `tools/web` | Exa search, guarded fetch |
| `examples/whr-agent` | the Webhook Relay agent: assembly, its `relay` and `docs` tool groups, SQLite resume, CLI |
| `cmd/relayagent` | four lines calling `examples/whr-agent/cli` |

The root package imports neither `tools/...` nor `workspace`. Tools are handed
in at construction — that is what keeps the agent's reach an explicit decision
of the embedding backend rather than an implicit property of the harness.

## 5. Permissions

A tool declares what it *does*, in one **scope**: a domain plus an access mask.

Domains: `routing`, `functions`, `schedules`, `logs`, `account`, `docs`, `web`,
`notes`, `playbooks`, `memory`, `knowledge`, `agents`.
Access bits: `see`, `change`, `run`, `drop`.

One scope per tool is a constraint, not an oversight. A tool that needs two
domains is doing two things and should be two tools — which is also why the
delivery log lives in its own domain rather than under routing: reading customer
traffic is a different kind of permission from reading configuration.

`run` exists separately from `change` for one reason: executing a transformation
function persists nothing, but a function can make outbound HTTP calls. It is a
side effect without a state change, and collapsing it into either neighbour
would misdescribe it.

A **grant** is one access mask per domain, held by a session. Presets:

| Grant | Adds |
|---|---|
| `locked` | nothing; the fallback for a mistyped grant name |
| `advisor` | see everything, docs, web, its own notes and playbooks |
| `assistant` | `routing:change`, `functions:change+run`, `schedules:change` |
| `custodian` | `drop` on routing, functions and schedules |

Grants are values. `Plus` and `Minus` return copies, so an elevation in one
session cannot leak into another that shares a preset — which is checked by a
test, because it is the kind of bug that would never show up in review.

Tools a grant does not permit are not advertised to the model at all. Offering
one invites the agent to plan around a capability it does not have, and then
apologise for it.

**Known limit, carried as a gap:** scopes are static and argument-blind.
`web_read` needs `web:see` whether the target is a documentation site or
something else. A guard can already inspect `Call.Args`, so argument-level
classification has a hook and no implementation.

## 6. Refusal, and the approval loop

A refused call is not a tool failure, and the two must not be collapsed.

The refusal carries the exact missing access — `routing:change`, not "denied" —
which lets a host ask a precise question rather than "allow the agent to do
more?". Two seams:

- `Session.Widen(scope)` applies for the rest of the conversation, including in
  the tool list the model is shown on the next turn. This is the button a
  product renders.
- The `AskFirst` guard decides per call, widening the call's grant by exactly
  the shortfall and nothing more.

The CLI implements the first, so the flow is demonstrated end to end.

## 7. Tools

Generic groups live in `tools/`; the Webhook Relay ones live beside the agent
that uses them, in `examples/whr-agent`. The test for which is which: could a
second, unrelated product take the group as a dependency?

**`examples/whr-agent/relay`** — buckets, inputs, outputs, functions, function
configuration, schedules, delivery logs, account. Three are worth calling out:

- `relay_test_function` is the closest thing to a REPL the agent gets, and the
  reason it can be trusted to author code. The write-run-fix loop happens
  against the product's sandbox, and the result comes back structured: the
  rewritten body and headers, any response set, whether forwarding stopped, and
  the driver error. The agent watches its own JavaScript fail and repairs it.
- `relay_delivery_log` is the antidote to guessing. Before writing a
  transformation, the agent can read a request that *actually arrived* on this
  account, rather than a documented payload or an imagined one.
- `relay_delivery` is where a diagnosis ends up. The list view clips bodies and
  carries no headers at all, and a signature mismatch or a content-type problem
  is a header problem; this returns one delivery whole. It is also the only
  view of what a transformation produced in production, because the stored
  request is the forwarded one, after any function on the input ran. There is
  no separate function-log stream to read: the API does not expose one, and a
  tool pretending otherwise would produce an agent confidently reporting logs
  it never saw.

`relay_function_config` lists the names of the variables a function reads with
`cfg.get("KEY")` — never their values, which are the credentials the mechanism
exists to keep out of function source, and equally out of a context window and
a stored transcript.

**`examples/whr-agent/docs`** — `docs_read`, locked to `webhookrelay.com`, preferring the
`.md` rendering, with `/llms.txt` as the index. The host allowlist is a constant
rather than configuration: making it configurable would quietly turn it into a
general fetcher with none of the guards the web package carries.

**`tools/web`** — `web_search` (Exa) and `web_read`. The address check lives in
`DialContext`, not before the request, because that is the only place immune to
DNS rebinding: the address dialled is the address checked, and a redirect gets
the same treatment because it dials again.

**`workspace`** — see §8.

## 8. The workspace

The agent cannot open a file. It can read files it is given.

A `Workspace` is a map in memory, scoped to one session and discarded with it.
Nothing in the package calls `os`, so a path is a key and not a path, and the
traversal, symlink, permission and TOCTOU problems that come with a real
filesystem do not arise. Quotas bound entries, entry size and total bytes, so a
runaway agent cannot exhaust host memory either.

Hosts seed it — from an upload, a support ticket, a captured payload — and the
CLI seeds it from `-file`, reading the file with the operator's own permissions.
The agent reads, writes and deletes within it, and uses it to keep a payload
sample, draft a function across turns before creating it, and park a long
document rather than fetching it twice.

Two rules that are not obvious and are therefore tested:

- **Seeded content is read-only to the agent.** Overwriting a captured payload
  with a guess would destroy the only reliable thing in the workspace.
- **Seeded content is labelled untrusted at read time**, in the same words used
  for web pages and delivery-log bodies. One phrase for every untrusted source
  is easier for a model to learn than three variations.

## 9. Budgets and honest failure

`Budget{MaxIterations, MaxTokens, PerToolTimeout, TurnTimeout, MaxOutputTokens}`.
Exhausting any of them ends the turn with an explicit `StopCause` and a sentence
telling the user the work is unfinished. It never fabricates a completion.

Stop reasons are carried through the provider boundary, `max_tokens` included —
most naive harnesses drop it, leaving a truncated tool call to be parsed as if
it were whole. Here a truncated turn's calls are **not executed** and are failed
back with an explanation, so the model retries smaller.

Provider errors are classified at the provider boundary: transient failures are
marked retryable and backed off; everything else ends the turn honestly.

## 10. Embedding contract

```go
// once
guides, _ := playbooks.Load(os.Getenv("PLAYBOOKS_DIR"))
provider := anthropicprov.New(anthropicprov.Config{Model: "claude-opus-5"})

// per request
api, _ := webhookrelay.NewWithAPIKey(tenant.RelayAPIKey)   // tenant-scoped
notes := workspace.New(workspace.Limits{})

kit, _ := harness.NewKit(
    relaytools.Tools(api, relaytools.Options{}),
    docstools.Tools(docstools.Options{}),
    webtools.Tools(webtools.Options{ExaAPIKey: exaKey}),
    workspace.Tools(notes),
    guides.Tools(),
)
kit = kit.Guarded(harness.LimitDuration(30*time.Second), harness.Record(audit))

session, _ := harness.NewSession(ctx, harness.Setup{
    Provider: provider, Kit: kit, Grant: harness.Assistant,
    Prompt: harness.BuildPrompt(harness.Brief{
        Grant: harness.Assistant, Playbooks: guides.Refs(), Workspace: true,
    }),
}, harness.DefaultBudget())
defer session.Close()
```

The tenant-scoped `api`, built per request from the authenticated caller, is the
security model. Everything above enforces it.

The prompt is derived from the same grant the session runs under, so an agent
cannot describe powers the kit will refuse. A host that assembles a grant by
hand gets an accurate description of it for free.

## 11. Measured performance and quality findings

![Prompt cache workflow: a stable shared prefix branches into conversation-specific histories](docs/diagrams/prompt-cache-workflow.svg)

The 2026-08-28/29 manual optimization pass used the
`tradingview-discord` scenario on the qwen3.8-flash-next lab endpoint. It began
with transcript inspection rather than speculative prompt rules. The observed
waste was repeated discovery, verbose code-mode return values, unnecessary
function test matrices, and cache fragmentation from conversation-derived
affinity keys.

Changes made from that evidence:

- derive `prompt_cache_key` from the exact common system-prompt-and-tools
  prefix, so matching hosts and grants share affinity across conversations;
- record aggregate and after-first cache hit rates plus uncached input tokens;
- record model-issued calls separately from all calls executed inside code
  mode;
- keep code-mode results compact and make its calling rules explicit—schemas
  match top-level tools, calls are synchronous, and repeated docs or syntax
  probes are unnecessary;
- add optional provider reasoning effort and thinking-token controls; and
- add deterministic efficiency observations to the eval scenario while keeping
  semantic end-state checks authoritative.

Measured results:

| Run | Trials | Solid | Model calls | Agent/provider time | Cache | Uncached input |
|---|---:|---:|---:|---:|---:|---:|
| Initial transcript | 1 | yes | 8 | 82.2s / 78.0s | 80.4% | 13,541 |
| Optimized `low`, warmed | 1 | yes | 5 | 16.0s / 15.3s | 89.6% | 3,428 |
| Optimized `low` + 256-token cap, warmed smoke | 1 | yes | 4 | 13.1s / 12.4s | 88.8% | 2,886 |
| Optimized `low`, concurrent validation | 3 | 3/3 | 14 | 25s wall / 47.0s provider sum | 59% aggregate, 72% after first | 38,920 |
| Optimized `none`, isolated concurrent validation | 3 | 2/3 | 14 | 17.5s wall / 36.6s provider sum | 82% | 17,802 |

The useful conclusions are narrower than “maximize the percentage”:

1. The optimized warmed `low` run cut wall time by about 80% and uncached input
   by 75% while retaining the required end state.
2. A >90% after-first cache hit rate is achievable for warmed sequential work;
   it is not a realistic invariant for cold starts or concurrent branching
   histories. The observed 67–82% concurrent range points to provider KV-cache
   capacity or scheduling pressure, not an unstable harness prefix.
3. Absolute uncached tokens are the companion metric. The 256-token cap lowered
   calls, time and uncached input even though the hit ratio moved from 89.6% to
   88.8%.
4. `none` is not a safe default: warm runs were fast, but one of three isolated
   concurrent trials missed required semantics. `low` is the current best
   measured operating point for this model and scenario.
5. Judge-free runs are appropriate for isolated latency measurement only.
   Deterministic state, trace and answer checks still run; broader quality
   claims require the full grading path.

![Evaluation and observability workflow: model-in-the-loop grading and runtime telemetry share the same measurement seam](docs/diagrams/eval-observability-workflow.svg)

The durability/analysis follow-up closes six concrete harness gaps:

1. Interrupted sequential batches now preserve the distinction between the
   first missing result (outcome unknown) and every later call (never run).
2. A session-bound durable inbox admits idempotent prompt IDs through
   `accepted → running → settled`; running work resumes from its checkpoint
   without appending the user request twice.
3. Per-attempt telemetry attributes cache misses with a content-free prefix
   hash, expected reusable/missed tokens, idle/prefix/provider changes and
   optional estimated USD waste.
4. Providers can expose minimal `ModelInfo`—context/output limits, tool and
   reasoning support, optional pricing—without a model-name catalog. Session
   compaction derives its window from that metadata when available.
5. Review findings have normalized rows and count/session aggregation across
   an explicit host-authorized set of session IDs; an empty set cannot become
   an accidental all-tenant query.
6. Durable provider and tool rows share turn, iteration, request and call IDs.
   Prometheus labels stay low-cardinality.

![Durable session workflow: admission, recovery, correlated telemetry, and offline finding aggregation](docs/diagrams/durable-session-workflow.svg)

Next experiments, in order:

- validate the 256-token reasoning cap with at least three trials each across
  function authoring, bulk environment setup and routing scenarios;
- run cold, warmed sequential and warmed concurrent profiles separately so
  cache locality is not averaged into one misleading number;
- correlate provider KV-cache capacity and queue scheduling with after-first
  cache misses using the new prefix/idle/provider attribution before changing
  the stable prompt prefix again;
- set regression thresholds on solid pass rate, uncached input, model calls and
  p50/p95 TTFT—not cache ratio alone; and
- promote a transcript-review heuristic only after the same evidence-backed
  failure recurs across sessions. Keep candidate generation offline and never
  let it mutate the runtime prompt automatically.

## 12. Phases

**Phase 1 — substrate (done)**
- [x] Scopes, grants, presets
- [x] Tool, Kit, guard chain, the single execution path
- [x] Provider interface and Anthropic implementation
- [x] Session goroutine, budgets, events, panic recovery, `Widen`
- [x] Turn loop with stop-reason and truncation handling
- [x] In-memory workspace with quotas and origin rules
- [x] Playbook loading and progressive disclosure
- [x] `examples/whr-agent/relay`, `examples/whr-agent/docs`, `tools/web`
- [x] CLI: `ask`, `chat`, `serve`, `sessions`, `tools`, `playbooks`, `check`

**Phase 2 — production fit (done, except the release chore)**
- [x] Context compaction at the token ceiling (`CompactPolicy`: anchored
      summary, retained tail, balanced cuts across earlier turns or inside one
      long tool loop, overflow recovered once — opencode's recipe)
- [x] Streaming provider path wired through to `Event` (`llm.Streamer`,
      `EventTextDelta`; implemented in both `openaiprov` and `anthropicprov`)
- [x] A second provider (`llm/openaiprov`, OpenAI-compatible; used by the
      eval suite against the lab qwen/glm endpoints)
- [x] Persist sessions so a conversation survives a process restart
      (`sessionstore/`: gorm-backed, `Setup.History` + synchronous
      `Setup.OnCheckpoint` at every durable boundary + `Setup.OnTurn` totals)
- [x] Persist prompt admission before queueing (`PromptAdmissions` and
      `sessionstore.Admissions`: idempotent accepted/running/settled records,
      automatic recovery, and resume without duplicate user text)
- [x] Reconcile interrupted sequential tool batches honestly (first missing
      outcome unknown; subsequent missing calls explicitly never run)
- [x] Cut a `webhookrelay-go` release and drop the `replace` directive
      (v0.6.0: crons, webhook logs, bearer auth, plus `WithContext`,
      `InvokeFunction` name resolution and `WithRateLimit` from PR #10)

**Phase 2.5 — loop quality (from the opencode architecture review)**
- [x] Doom-loop interruption (`Budget.MaxRepeats`)
- [x] Prompt-cache routing (`Request.CacheKey` → `prompt_cache_key`; sessions
      fingerprint the common system-and-tools prefix instead of fragmenting it
      by conversation; moving Anthropic breakpoint on the latest user message)
- [x] Approval denial with feedback (`AskFirst`, `Refusal`)
- [x] Tool-less wrap-up on the final budgeted step
- [x] Retry events + `Retry-After`; typed context overflow, never retried
- [x] Kit-wide `LimitOutput` guard with a first-party, lossless, quota-bounded
      workspace spill callback and manifest-based retrieval
- [x] QA path: `evalkit` engine + `evals` environment + `harnesstest`
      conformance suites + `observe` metrics/logging + `agenteval` CLI
- [x] Offline transcript review (`sessionreview` deterministic findings plus
      optional tool-less model review; `sessionstore` snapshots and persists
      evidence-backed heuristic candidates without applying them)
- [x] Provider-performance telemetry: per-attempt latency and failures, true
      streamed TTFT for text/reasoning/tool calls, output tokens/sec,
      Prometheus collectors, eval reports and batched sessionstore persistence
- [x] Content-free trace correlation and cache-miss attribution (turn/request/
      call IDs; prefix hash, expected and missed tokens, idle/prefix/provider
      changes, and optional price-based wasted-cost estimate)
- [x] Provider-advertised minimal model metadata (`llm.ModelInfo`) for automatic
      compaction limits, feature visibility and optional pricing without a
      centrally maintained model catalog
- [x] Cross-session finding analytics with normalized finding rows and grouped
      stats, always bounded to explicit host-authorized session IDs
- [x] Cache/loop optimization from live transcript evidence: content-derived
      system-and-tools affinity keys, aggregate plus after-first and uncached
      input reporting, optional reasoning effort/budget controls, bounded
      code-mode results, and eval observations for model-issued/executed calls.
      On qwen3.8-flash-next, warmed sequential trials reached 93–95% cache;
      three concurrent branching histories fell to 67–82%, identifying provider
      KV-cache pressure rather than an unstable harness prefix. A 256-token
      reasoning cap reduced one warmed run from 5 calls/15.3s/3,428 uncached
      tokens to 4 calls/12.4s/2,886 uncached tokens even though its ratio rounded
      down from 90% to 89%—the reason uncached tokens are the companion metric.
      See §11 for the measurements, caveats and next experiments.

**Phase 3 — depth**
- [x] Code mode (`tools/codemode`): one goja program, many kit calls — every
      in-program call authorized and guarded; catalog = `Kit.Available` minus
      code mode itself; `code_docs` progressive disclosure; `Askable` option
      for the AskFirst approval flow; per-call resetting timeout + call budget
- [x] Argument-level classification in a guard, using `Call.Args` — the
      `Restrict` guard: deny-only wildcard rules over tool name and argument
      values, layered over the typed Grant, never widening it
- [x] Human cancellation and steering (`CancelTurn`, `Steer`): completed calls
      stay durable, unrun calls are explicitly answered, replacement guidance
      continues in the same conversation
- [x] Tenant-scoped long-term semantic memory for facts, preferences,
      decisions and goals, with host-captured identity and optional embeddings
- [x] Cached host-authorized `llms.txt` knowledge catalogs; child HTTP reads
      must be exact same-origin links from the current index
- [x] Subagents as bounded child sessions: `delegate_research` runs independent
      tasks concurrently; `agents:run` gates model spend, children inherit
      parent denials, an innermost cap defeats widening guards, and cancellation
      returns completed sibling reports for human steering
- [ ] Make parent synthesis after delegation solid. Deterministic simulation
      reduces three independent two-stage investigations from six serial model
      stages to two concurrent waves (3x shorter), and cancellation/steering
      preserves completed evidence while replacement tasks run exactly once.
      In the 2026-08-28 live eval, the model correctly avoided delegation for a
      single lookup in 3/3 trials and selected three-way concurrent delegation
      in 3/3 multi-source trials, but only 1/3 multi-source trials synthesized
      efficiently to completion; the failures repeated a lookup or exhausted
      the parent iteration budget on unrelated tools.
- [ ] Domain-scoped sub-loops, so the top-level tool list stays small as the
      surface grows
- [ ] Response caching on the docs reader
- [ ] Function config (`cfg.get`) management, so the agent can wire a secret
      without ever seeing its value
