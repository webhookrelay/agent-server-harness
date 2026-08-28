# AGENTS.md

Instructions for agents and humans working **on** this repository.

> `CLAUDE.md` and `.claude/skills/` are symlinks to this file and to `skills/`.
> `AGENTS.md` is the source of truth; the Claude paths exist for compatibility.

---

## 1. What this is

An embeddable Go agent that drives [Webhook Relay](https://webhookrelay.com),
running as a goroutine **inside a backend process**. It is a library first;
`cmd/relayagent` is the CLI and the reference host.

The agent has **no filesystem, no shell, and no in-process code execution**. It
configures routing and writes transformation functions by calling the Webhook
Relay API, and it tests the JavaScript it writes inside Webhook Relay's own goja
sandbox — never in ours.

For the product-facing description, read `README.md`. For rationale and
roadmap, `PLAN.md`. This file is the working agreement.

## 2. Goals, in priority order

1. **Never do damage on a customer's account.** A wrong answer is recoverable; a
   deleted production bucket is not. Every constraint below serves this.
2. **Be honest about what happened.** Report what was done, what was refused,
   and what is unfinished. A partial answer labelled partial is useful; a
   confident wrong one is a support ticket.
3. **Be genuinely useful at the hard part** — authoring and testing
   transformation functions, and diagnosing deliveries that fail.
4. **Stay embeddable.** Any backend should be able to take this as a dependency
   and give it a tenant-scoped client. No global state, no ambient config.
5. **Stay legible.** A reviewer should be able to tell what an agent can reach
   by reading one grant and one kit assembly.

Explicitly *not* goals: a coding agent, a CLI product, multi-machine execution,
running arbitrary code in-process. The one carved exception is `tools/codemode`
(opt-in, like `Destructive`): agent-written JavaScript runs in a goja
interpreter whose only bound capability is the kit itself, so every in-program
call still passes the grant check and the guard chain. The calling convention
changes; the authority does not.

## 3. Design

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

### The four types

| Type | Is |
|---|---|
| `Tool` | One named operation. `Invoke` receives no path, no working directory, no command runner, no account id. |
| `Scope` | A `Domain` plus an `Access` mask — `routing:change`. Each tool declares exactly one. |
| `Grant` | What a session may do: one access mask per domain. A value, so widening returns a copy. |
| `Session` | One conversation, bounded by a `Budget`, emitting `Event`s. |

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

### Permission model

Domains: `routing`, `functions`, `schedules`, `logs`, `account`, `docs`, `web`,
`notes`, `playbooks`.
Access: `see`, `change`, `run`, `drop`.

Presets: `locked` ⊂ `advisor` ⊂ `assistant` ⊂ `custodian`. `assistant` is the
everyday grant and deliberately excludes `drop`.

`run` is separate from `change` for one case: executing a transformation
persists nothing but can make outbound HTTP calls. A side effect without a state
change.

Deleting tools carry a **second, independent lock**: they are not registered
unless the host passes `Destructive: true`. The host decides whether the tool
exists; the grant decides whether this session may use it.

## 4. Layout

| Path | Holds |
|---|---|
| `*.go` (root) | `Tool`, `Scope`, `Grant`, `Kit`, `Guard`, `Session`, the loop, `Event`, prompt |
| `llm/`, `llm/anthropicprov/`, `llm/openaiprov/` | provider-neutral inference boundary; Anthropic and OpenAI-compatible implementations |
| `workspace/` | the in-memory file store and its tools |
| `playbooks/` | loading `SKILL.md` guides for the **running agent** |
| `tools/relay`, `tools/docs`, `tools/web`, `tools/fs` | capability groups — `tools/fs` is a virtual filesystem over an `afero.Fs` the host constructs (in-memory, jailed dir, or read-only) |
| `tools/codemode` | one JS program, many tool calls: goja over `Kit.Run`, catalog hidden by grant, `code_docs` for progressive disclosure — see the §2 exception |
| `cmd/relayagent/` | CLI and reference host |
| `harnesstest/` | generic validation: the scripted provider and the testify conformance suites (`KitSuite`, `LoopSuite`) any host runs against its own assembly |
| `observe/` | the operational seam: `Metrics` with a Prometheus implementation, guard and turn observers, and the pluggable `Logger` with slog bridges |
| `sessionstore/` | gorm-backed conversation persistence: pass a `*gorm.DB` (or a postgres URL), get resumable histories plus tool-call analytics |
| `evalkit/` | the generic eval engine: scenarios, concurrent trials, grading, judge, reports — product-agnostic; environments plug in |
| `evals/`, `cmd/agenteval/` | the Webhook Relay evalkit environment: fake Relay API, JS sandbox, state checks, scenarios — see `evals/README.md` |
| `skills/` | agent skills for working **on this repo** — see §6 |

**`playbooks/` and `skills/` are different things.** `playbooks/` is Go code
that loads runtime guides from
[github.com/webhookrelay/skills](https://github.com/webhookrelay/skills), which
teach the agent to drive the product. `skills/` is documentation that teaches a
developer to build the harness. Do not point `-playbooks` at this repository.

## 5. Working agreements

**Commands.**

```bash
go build ./... && go vet ./... && go test ./...   # the whole check, a few seconds
go run ./cmd/relayagent check                     # verify wiring; no model call
go run ./cmd/relayagent tools -full               # what the agent can reach
go run ./cmd/agenteval list                       # the eval scenarios; no model call
go run ./cmd/agenteval run -trials 3              # model-in-the-loop QA — needs a model endpoint
```

Tests need no network and no credentials. If a change makes them need either,
that is the finding. Evals are the deliberate exception: they call a real
model (and nothing else — the Relay API they hit is an in-memory fake), so
they run on demand, never in CI. A change to the prompt, a tool's `Purpose`,
or a grant deserves an eval run and an `agenteval compare` against the previous
report; a change to behaviour still needs a deterministic test first.

**Comments.** Explain *why*, never *what*. A comment restating the code is
noise; a comment recording a decision, a constraint, or a trap someone already
fell into is the only kind worth keeping. Examples of the good kind in this
repo: why the SSRF check sits in `DialContext`, why `::ffff:0:0/96` must not be
re-added, why tool calls run sequentially, why host-seeded files are read-only.

**Naming.** Product vocabulary, not implementation vocabulary. Bucket, input,
output, function, delivery — the words in the dashboard.

**Tests ship with behaviour.** A change to what a tool can reach, what a grant
permits, or how the loop handles a stop reason needs a test. See
`skills/testing-the-harness`. New test code uses testify; `harnesstest` holds
the generic conformance suites — run `KitSuite` against any new assembly, and
`LoopSuite` against any new guard chain, before writing bespoke tests.

**Dependencies stay few.** Currently: the Anthropic SDK, the Webhook Relay SDK,
yaml, testify (tests and the `harnesstest` suites), the Prometheus client
(`observe/` only), afero (`tools/fs` only — the host-constructed virtual
filesystem), goja (`evals/` and `tools/codemode` — the fake sandbox must actually run the
JavaScript the agent writes, because a probing model unmasks a canned one),
and gorm with its postgres driver (`sessionstore/` only; tests use a pure-Go
sqlite). Adding one needs a reason better than convenience.

**Do not.**
- Add a general-purpose primitive — file read, shell, SQL, unrestricted HTTP.
- Put an account, tenant or customer identifier in a tool's parameters.
- Return an SDK type to the model; project it, and leave credentials out.
- Add a domain to `readEverything()` without deciding deliberately — it widens
  every grant at once.
- Move the SSRF check out of the dialer.
- Log `Call.Args` unredacted.

## 6. Agent skills

Read the relevant one **before** the work, not after review.

| Skill | Read it when |
|---|---|
| [`skills/building-tools`](skills/building-tools/SKILL.md) | Adding or changing a tool — the `Tool` struct, choosing a scope, params, shaping results, writing a `Purpose` the model acts on |
| [`skills/expanding-capabilities`](skills/expanding-capabilities/SKILL.md) | Adding a domain, a tool package, a guard, a provider, or a new kind of memory |
| [`skills/testing-the-harness`](skills/testing-the-harness/SKILL.md) | Writing tests, or reviewing a change that has none |
| [`skills/harness-security`](skills/harness-security/SKILL.md) | Anything touching `tools/`, `workspace/`, secrets, or tenancy — includes the review checklist |

Each skill's `_examples/` holds runnable-shaped sample code. The underscore
keeps it out of the Go build, and out of `playbooks.Load`.

## 7. Known gaps

Carried deliberately, listed in `PLAN.md` §11 with the phase that resolves them.

- Compaction exists (`CompactPolicy`) but is opt-in: the host must supply the
  model's context window, and only proactive-plus-one-overflow recovery is
  attempted.
- Streaming is implemented in `openaiprov` only; `anthropicprov` still
  collects a full turn before the loop sees it.
- Scopes are argument-blind by design; the `Restrict` guard closes the gap
  opt-in with deny-only argument rules ("may delete buckets, never prod-*").
  Hosts that install no rules keep the old behaviour.
