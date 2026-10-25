# AGENTS.md

Instructions for agents and humans working **on** this repository.

> `AGENTS.md` is the source of truth. `CLAUDE.md` imports it (`@AGENTS.md`)
> and `.claude/skills/` symlinks to `skills/`; the Claude paths exist for
> compatibility and hold nothing of their own.

---

## 1. What this is

An embeddable Go agent harness, running as a goroutine **inside a backend
process**. It is a library first. The agent it was built for — the one driving
[Webhook Relay](https://webhookrelay.com) — lives in `examples/whr-agent`,
along with the two tool groups that know what Webhook Relay is;
`cmd/relayagent` is four lines that call its CLI.

The agent has **no shell**, and by default no filesystem and no in-process
code execution. The two exceptions are opt-in and host-constructed: `tools/fs`,
a virtual filesystem over an `afero.Fs` the host builds (in-memory, jailed
directory, or read-only), and `tools/codemode`, a goja interpreter whose only
capability is the kit itself (the carve-out in §2). It configures routing and
writes transformation functions by calling the Webhook Relay API, and the
JavaScript it writes for the product is tested inside Webhook Relay's own goja
sandbox, not run as a transformation in ours.

For the product-facing description, read `README.md`. For rationale and
roadmap, `PLAN.md`. This file is the working agreement.

## 2. Non-negotiables, in priority order

These are properties of the **product** — the runtime agent this repo builds —
not instructions to you, the developer. Your job is to preserve them: every
rule later in this file traces back to one of these, and when a change forces a
trade-off between two, the lower number wins.

1. **The runtime agent never does damage on a customer's account.** A wrong
   answer is recoverable; a deleted production bucket is not. Every constraint
   below serves this.
2. **The runtime agent is honest about what happened.** It reports what was
   done, what was refused, and what is unfinished. A partial answer labelled
   partial is useful; a confident wrong one is a support ticket.
3. **The runtime agent is genuinely useful at the hard part** — authoring and
   testing transformation functions, and diagnosing deliveries that fail.
4. **The library stays embeddable.** Any backend can take it as a dependency
   and give it a tenant-scoped client. No global state, no ambient config.
5. **The design stays legible.** A reviewer can tell what a runtime agent can
   reach by reading one grant and one kit assembly.

Explicitly *not* goals: a coding agent, a CLI product, multi-machine execution,
running arbitrary code in-process. The one carved exception is `tools/codemode`
(opt-in, like `Destructive`): agent-written JavaScript runs in a goja
interpreter whose only bound capability is the kit itself, so every in-program
call still passes the grant check and the guard chain. The calling convention
changes; the authority does not.

## 3. A note from the maintainer

This project is at its beginning, and the fastest way to ruin it is to let it
grow clever. Some standing preferences, so you don't have to guess:

- **Simple, synchronous, inspectable designs win.** Codemode is a plain goja
  interpreter with no event loop; tool calls run sequentially; the eval engine
  is one Go package. When you're choosing between a mechanism someone can read
  in an afternoon and one that's impressive, pick the readable one.
- **Generic core, product edges.** When a piece could serve any agent product
  (`evalkit`, `harnesstest`, `observe`), keep the Webhook Relay knowledge out
  of it and plug it in from the edge. That split has already paid for itself
  several times; protect it. The test is whether a second, unrelated product
  could take the piece as a dependency — if not, it belongs in `examples/`,
  which is why `relay` and `docs` are no longer under `tools/`.
- **Ambitious ideas are welcome; complexity must pay rent.** Propose the bigger
  design — but the burden of proof is on the added moving part, not on the
  simple version.
- **I watch the prompt-cache hit rate.** The eval report prints it. Changes
  that break the stable system-prompt-and-tools prefix make every session
  slower and more expensive; treat a drop as a regression.
- **These are defaults, not law.** An explicit instruction in the conversation
  overrides anything in this file **except** the §5 invariants and the security
  rules in §6 — changing those is a design decision to raise, not a preference
  to override.

## 4. Vocabulary

Words this repo uses precisely. Use them the same way in code, comments,
commits, and answers.

| Term | Means |
|---|---|
| **the agent** | Overloaded. *The runtime agent* is what this library builds — the thing driving Webhook Relay for a customer. *You*, working on this repo, are a different agent. When it's ambiguous, say which. |
| **host** | The backend that embeds the library, constructs every capability, and decides the grant. The harness never assumes; the host assembles. |
| bucket, input, output, function, delivery | Product vocabulary — the words in the Webhook Relay dashboard. Prefer these over implementation words in naming and in anything the model reads. |
| `Tool`, `Scope`, `Grant`, `Kit`, `Guard`, `Session`, `Budget` | The harness types — defined in §5. |
| **workspace / memory / files** | Three storage-shaped things; don't say one for another. The *workspace* (`notes` domain) is session-scoped and in-memory. *Memory* (`memory` domain) is tenant-scoped facts that persist across sessions. *Files* (`files` domain) is `tools/fs`, a host-constructed virtual filesystem. |
| **playbook** | A runtime guide loaded by the `playbooks/` package from [webhookrelay/skills](https://github.com/webhookrelay/skills) that teaches the *runtime agent* to drive the product. |
| **skill** | A document in `skills/` that teaches a *developer* (human or agent) to build this harness. Playbooks and skills are different things; see §12. |
| **specialist** | A named sub-agent the parent calls as one tool: a focused prompt plus its own kit, from `specialists/`. Neither a skill nor a playbook — it is code and capability, not a document. The parent sees N specialists instead of N×M tools. |
| **attachment** | Non-text content on a *user* message — an image the host attached. Bytes, never a URL: see `llm.Attachment`. Not to be confused with *files* (`tools/fs`), which the agent reads and writes itself. |
| **test** | Deterministic, no network, no credentials, runs in CI. Proves the machinery. |
| **eval** | Model-in-the-loop QA (`evals/`, `cmd/agenteval`). Calls a real model against an in-memory fake Relay API; costs money; never runs in CI. Proves behaviour. |
| **scenario / seed / trial** | One eval task in YAML / the fake account state before the agent arrives / one graded run of it. |
| **solid** | Every trial of a scenario passed (pass^k). The honest headline figure; a scenario passing 2 of 3 trials is not done. |
| **reference solution** | The scripted pair in `evals/evals_test.go` proving a scenario can pass and can fail. A scenario without one may silently measure nothing. |

## 5. Design

### The security premise

A goroutine cannot be sandboxed. It shares the process address space, file
descriptors and network of its host, and can panic the process. Seatbelt,
landlock and bwrap are unavailable and would not help.

So safety runs the other way: **the agent is never handed a primitive that could
do damage.** Every capability is an object a host constructed and scoped before
the agent existed. This is the load-bearing idea; everything else follows.

### Layers

```
host backend
  └─ Session          one conversation: goroutine, channels, budgets, recovery
       └─ loop        infer → run calls → append results → repeat
            └─ Kit.Run  resolve · guard chain · grant check · panic containment
                 └─ Tool   one named operation, closing over a scoped client
```

### The harness types

| Type | Is |
|---|---|
| `Tool` | One named operation. `Invoke` receives no path, no working directory, no command runner, no account id. |
| `Scope` | A `Domain` plus an `Access` mask — `routing:change`. Each tool declares exactly one. |
| `Grant` | What a session may do: one access mask per domain. A value, so widening returns a copy. |
| `Kit` | The assembled set of tools a session runs against. `Kit.Run` is the sole execution path: resolve, guard chain, grant check, panic containment. |
| `Guard` | Host-installed middleware around every run — `AskFirst`, `Restrict`, `LimitDuration`, `LimitOutput`, `Record`; `Except` exempts named tools from one guard (a human's wait is not machine time). The grant check is **not** a guard: it lives inside `Kit.Run` so no host can forget it. |
| `Session` | One conversation, bounded by a `Budget`, emitting `Event`s. `Setup.TurnContext` adds per-turn host facts (current inventory) to the prompt without storing them. |
| `Child` | A sub-agent session running inside a tool call, registered with its parent so a host can watch it on the same event stream and stop it alone. Stopping is a signal the tool unwinds gracefully, not a kill. |
| `Budget` | Per-session limits — iterations, wall clock, tokens, and `MaxRepeats`, the doom-loop bound. Exhaustion is a named `StopCause`, never a silent success. |

### Invariants

These hold or the design does not. Changing one is a design decision, not a
refactor.

1. **The root package imports neither `tools/...` nor `workspace`.** What the
   agent can reach is assembled by the host, never assumed by the harness.
2. **`Kit.Run` is the only path by which a tool executes.** There is no second
   entry point, and the grant check lives inside it rather than in a guard so a
   host cannot omit it.
3. **One scope per tool.** A tool needing two domains is doing two things.
4. **Tools a grant does not permit are never shown to the model.** Advertising
   one invites a plan built around a capability that does not exist.
5. **Account identity lives in a closure, never in a parameter.** The model will
   supply an id it invented.
6. **Nothing in `workspace` calls `os`.** A path there is a map key.
7. **Refusal is distinct from failure.** A refusal names the exact missing
   access so a host can ask a precise question.
8. **A truncated turn's tool calls are not executed.** Their arguments may be
   half-written.
9. **Budget exhaustion never reports success.** `StopCause` says what happened
   and the agent says so in prose.
10. **An event carrying `Child` is a sub-agent's work, never the parent's.** A
    child's end is `EventChildDone`; `EventDone` always means the parent turn
    finished. A host that conflates them stops rendering mid-conversation.

### Permission model

Root domains (`scope.go`): `routing`, `functions`, `schedules`, `logs`,
`account`, `docs`, `web`, `notes`, `playbooks`, `memory`, `knowledge`, `agents`.
`Domain` is an open string, so a tool package can declare its own without a
root change — `tools/fs` brings `files`, `tools/codemode` brings `code`,
`tools/wait` brings `clock`, `tools/ask` brings `ask`.
Access: `see`, `change`, `run`, `drop`.

Presets: `locked` ⊂ `advisor` ⊂ `assistant` ⊂ `custodian`. `assistant` is the
everyday grant and deliberately excludes `drop`.

`run` marks a side effect without a state change — it persists nothing but
reaches outside the account: executing a transformation can make outbound HTTP
calls, and fetching from the open web (`web:run`) is the same shape. That is
why it is separate from `change`.

Deleting tools carry a **second, independent lock**: they are not registered
unless the host passes `Destructive: true`. The host decides whether the tool
exists; the grant decides whether this session may use it.

## 6. Ways to hurt yourself

Each rule here exists because the failure already happened or is one keystroke
away. Operational first, then design.

1. **Evals call a real model and cost money.** Never wire them into CI, a
   pre-commit hook, or a retry loop. Run them deliberately (§9), read the
   report, keep it for `compare`.
2. **When the eval endpoint fails, suspect the lab before the harness.** The
   endpoint lives on the tailnet (`node06`; see `.env`). Check
   `Tailscale status` and `curl $EVAL_LLM_BASE_URL/models` first — the serving
   process has been down while the host was up, and an hour was lost debugging
   the wrong layer.
3. **Never fake what the model can probe.** A model under eval wrote a
   nonce-echoing function, proved our canned sandbox wasn't executing code, and
   honestly reported its work untested. That's why the fake sandbox runs real
   goja and why `invoke` fixtures are scripted overrides only.
4. **Do not point `-playbooks` at this repository.** `skills/` teaches
   developers; playbooks teach the runtime agent. Loading one as the other
   pollutes the runtime agent's context with harness internals.
5. **Eval reports do not get committed.** They contain full transcripts. Keep
   them locally for `compare`; `.gitignore` covers `eval-report*.json`.
   (`.env` *is* committed on purpose — it points at a private tailnet lab and
   nothing else.)

And the design rules — violating one of these is a security review finding, not
a style nit:

- Do not add a general-purpose primitive — file read, shell, SQL, unrestricted
  HTTP.
- Do not put an account, tenant or customer identifier in a tool's parameters.
- Do not return an SDK type to the model; project it, and leave credentials out.
- Do not add a domain to `readEverything()` without deciding deliberately — it
  widens every grant at once.
- Do not move the SSRF check out of the dialer.
- Do not log `Call.Args` unredacted.

## 7. Hit every surface

A change here is rarely one file. Before calling work done, walk the row that
matches it:

| You changed | Also touch |
|---|---|
| A tool (new or edited) | Its one `Scope`; a `Purpose` the model can act on; projected results (no SDK types); registration in its group; tests; `KitSuite` against the assembly; eyeball `relayagent tools -full` |
| A specialist (new or edited) | Its one gating `Scope` and a `Ceiling` that covers it; a kit that omits every delegation tool; a `Prompt` stable for equal grants; `KitSuite` against the group's tools |
| A domain (new) | The domain list in §5; a deliberate preset decision (`readEverything()`?); the grant tests |
| The prompt, a `Purpose`, or a grant | A deterministic test for the behaviour, **then** an eval run and `agenteval compare` against the previous report — including the cache-hit rate |
| The loop, a stop cause, or a guard | `LoopSuite`; a bespoke test for the new path |
| An eval scenario (new) | Its reference-solution pair in `evals_test.go` — correct run passes, null run fails |
| A package or dependency (new) | The layout table (§11) and the dependency list (§13), in this file, in the same change |
| Anything product-specific | Whether it belongs in `examples/` rather than the core — the core must not acquire a favourite product |
| A pattern a skill teaches | The skill in `skills/` — stale teaching is worse than none |

## 8. Runbooks

```bash
go build ./... && go vet ./... && go test ./...   # the whole check, a few seconds
go run ./cmd/relayagent check                     # verify wiring; no model call
go run ./cmd/relayagent tools -full               # what the agent can reach
go run ./cmd/agenteval list                       # the eval scenarios; no model call
```

Model-in-the-loop QA — needs the lab endpoint:

```bash
source .env                                       # node06 lab endpoint + token
go run ./cmd/agenteval run -trials 3              # 1 trial is a smoke test; 3+ when it matters
go run ./cmd/agenteval run -filter <name> -v      # one scenario, tool calls streamed
go run ./cmd/agenteval compare old.json new.json  # per-scenario pass-rate deltas
```

If the endpoint doesn't answer, see §6.2 before debugging the harness.
`evals/README.md` is the full manual: scenario YAML shape, check kinds, the
grading order (end state > trace > answer > judge), and validation rules.

## 9. Verification policy

Tests need no network and no credentials. If a change makes them need either,
that is the finding. Evals are the deliberate exception: they call a real
model (and nothing else — the Relay API they hit is an in-memory fake), so
they run on demand, never in CI. A change to the prompt, a tool's `Purpose`,
or a grant deserves an eval run and an `agenteval compare` against the previous
report; a change to behaviour still needs a deterministic test first.

**Tests ship with behaviour.** A change to what a tool can reach, what a grant
permits, or how the loop handles a stop reason needs a test. See
`skills/testing-the-harness`. New test code uses testify; `harnesstest` holds
the generic conformance suites — run `KitSuite` against any new assembly, and
`LoopSuite` against any new guard chain, before writing bespoke tests.

## 10. Commits and artifacts

- **One concern per commit**, imperative subject, the *why* in the body when it
  isn't obvious from the diff. The history is the design log; recent commits
  are the model to follow.
- Commit or push only when asked.
- **Working artifacts stay out of git**: eval reports, scratch notes, plans,
  half-finished experiments. If an eval result matters, its conclusion goes in
  a commit message or `PLAN.md`, not the JSON.

## 11. Layout

| Path | Holds |
|---|---|
| `*.go` (root) | `Tool`, `Scope`, `Grant`, `Kit`, `Guard`, `Session`, `Child`, the loop, `Event`, prompt |
| `llm/`, `llm/anthropicprov/`, `llm/openaiprov/` | provider-neutral inference boundary, optional deployment-supplied `ModelInfo`, image attachments on user messages; Anthropic and OpenAI-compatible implementations |
| `workspace/` | the in-memory file store, its tools, and lossless oversized-output spilling |
| `memory/` | tenant-scoped persistent facts/goals, semantic retrieval, and the OpenAI-compatible embedder |
| `subagents/` | bounded concurrent child sessions; research grants inherit parent denials and cannot mutate or recurse; each child is visible on the parent event stream and individually stoppable |
| `specialists/` | named sub-agents: one model-facing tool each, hiding a focused prompt and its own kit; child grant is the host ceiling intersected with the parent call, minus `agents` |
| `playbooks/` | loading `SKILL.md` guides for the **running agent** |
| `tools/knowledge`, `tools/web`, `tools/fs` | product-agnostic capability groups — knowledge follows cached host-authorized catalogs; `tools/fs` is a virtual filesystem over an `afero.Fs` the host constructs (in-memory, jailed dir, or read-only) |
| `tools/codemode` | one JS program, many tool calls: goja over `Kit.Run`, catalog hidden by grant, `code_docs` for progressive disclosure — see the §2 exception |
| `tools/ask` | `ask_user` (`ask:run`): a structured multiple-choice question to the human mid-turn; the host does the asking (`Options.Ask`) and publishes `EventQuestionAsked`/`EventQuestionAnswered`; install `LimitDuration` with `harness.Except(..., ask.Name)` |
| `tools/wait` | a bounded pause (`wait` tool, `clock:run`): the polling primitive for things that change on their own timetable; opt-in like code mode, cancelled with the turn |
| `examples/` | complete agents built on the harness; product knowledge lives here, never in the core |
| `examples/whr-agent/` | the Webhook Relay agent: `New` is the assembly a backend copies, `relay/` and `docs/` are its two product tool groups, `cli/` is the terminal front end, `sqlite.go` gives it resumable conversations |
| `cmd/relayagent/` | four lines calling `examples/whr-agent/cli` |
| `harnesstest/` | generic validation: the scripted provider and the testify conformance suites (`KitSuite`, `LoopSuite`) any host runs against its own assembly |
| `observe/` | the operational seam: `Metrics` with Prometheus tool/turn/token plus provider latency, TTFT and throughput collectors, and the pluggable `Logger` with slog bridges |
| `sessionstore/` | gorm-backed conversation persistence: durable idempotent prompt admission, resumable histories, batched correlated inference/cache telemetry, tool-call analytics and queryable transcript-review findings |
| `sessionreview/` | offline transcript inspection and optional tool-less model review: evidence-backed findings and inert heuristic candidates |
| `evalkit/` | the generic eval engine: scenarios, concurrent trials, grading, judge, reports — product-agnostic; environments plug in |
| `evals/`, `cmd/agenteval/` | the Webhook Relay evalkit environment: fake Relay API, JS sandbox, state checks, scenarios — see `evals/README.md` |
| `skills/` | agent skills for working **on this repo** — see §12 |

## 12. Agent skills

Conditional procedure lives in a skill; standing constraint lives in this file.
Read the relevant skill **before** the work, not after review.

| Skill | Read it when |
|---|---|
| [`skills/building-tools`](skills/building-tools/SKILL.md) | Adding or changing a tool — the `Tool` struct, choosing a scope, params, shaping results, writing a `Purpose` the model acts on |
| [`skills/expanding-capabilities`](skills/expanding-capabilities/SKILL.md) | Adding a domain, a tool package, a guard, a provider, or a new kind of memory |
| [`skills/testing-the-harness`](skills/testing-the-harness/SKILL.md) | Writing tests, or reviewing a change that has none |
| [`skills/harness-security`](skills/harness-security/SKILL.md) | Anything touching `tools/`, `workspace/`, secrets, or tenancy — includes the review checklist |

Each skill's `_examples/` holds runnable-shaped sample code. The underscore
keeps it out of the Go build, and out of `playbooks.Load`.

**`playbooks/` and `skills/` are different things.** `playbooks/` is Go code
that loads runtime guides from
[github.com/webhookrelay/skills](https://github.com/webhookrelay/skills), which
teach the agent to drive the product. `skills/` is documentation that teaches a
developer to build the harness. Do not point `-playbooks` at this repository.

## 13. Engineering taste

**Comments.** Explain *why*, never *what*. A comment restating the code is
noise; a comment recording a decision, a constraint, or a trap someone already
fell into is the only kind worth keeping. Examples of the good kind in this
repo: why the SSRF check sits in `DialContext`, why `::ffff:0:0/96` must not be
re-added, why tool calls run sequentially, why host-seeded files are read-only.

**Naming.** Product vocabulary, not implementation vocabulary. Bucket, input,
output, function, delivery — the words in the dashboard.

**Dependencies stay few.** Currently: the Anthropic SDK, the Webhook Relay SDK,
yaml, testify (tests and the `harnesstest` suites), the Prometheus client
(`observe/` only), afero (`tools/fs` only — the host-constructed virtual
filesystem), goja (`evals/` and `tools/codemode` — the fake sandbox must actually run the
JavaScript the agent writes, because a probing model unmasks a canned one),
gorm with its postgres driver (`sessionstore/` and `memory/`), and a pure-Go
sqlite (tests, and `examples/whr-agent` so the CLI has resumable conversations
without a database to run). Adding one needs a reason better than convenience.

## 14. Known gaps

Carried deliberately; `PLAN.md` holds the rationale and the phase roadmap.

- Compaction exists (`CompactPolicy`) but is opt-in: the host must supply the
  model's context window. It can cut a balanced prefix inside one long tool
  loop, and only proactive-plus-one-overflow recovery is attempted.
- Scopes are argument-blind by design; the `Restrict` guard closes the gap
  opt-in with deny-only argument rules ("may delete buckets, never prod-*").
  Hosts that install no rules keep the old behaviour.
- Multimodal input is images only, and bytes only. No PDF, audio or video: a
  media type a provider silently drops would produce an agent answering
  confidently about something it never received, so the allowlist in
  `llm.SupportedMediaTypes` is what the providers here can actually send. A
  URL is refused on purpose — the provider would fetch it from its own network,
  outside the dialer where the SSRF check lives.
- `sessionstore` persists attachment bytes with the history, so a turn carrying
  screenshots writes a large row. That is deliberate: a resumed conversation
  that silently lost its images is the honesty failure, not the disk.

## 15. Maintaining this file

Rules earn their place through observed failure, and they pay rent in context
tokens forever after. When adding one, name the incident it comes from (as §6
does). When a rule describes something an agent can now discover by reading the
code, or guards against a failure that stopped happening, delete it. A
conditional, multi-step procedure belongs in a skill with a "read it when"
trigger, not here. Audit real transcripts before writing a rule — a rule
against a failure that never occurred is speculation wearing a seatbelt.
