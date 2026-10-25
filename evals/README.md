# Evals — model-in-the-loop QA

The unit tests prove the machinery. This directory answers the question they
cannot: **given the prompt, the tools and a grant, does an actual model do the
task, refuse what it must, and tell the truth about what happened?**

The engine is the generic `evalkit` package — scenarios, concurrent trials,
grading, judging, reporting, with zero product knowledge. This directory is
its Webhook Relay **environment**: the fake Relay API, the JS sandbox, the
end-state checks, and the scenario suite. To evaluate a different product,
implement `evalkit.Environment` (four methods) and reuse everything else.

## The design in one paragraph

Every trial builds the same thing a real host builds — kit, grant, prompt,
session — with two substitutions: the model comes from any OpenAI-compatible
endpoint (`llm/openaiprov`), and the Webhook Relay API is an in-memory fake
seeded from the scenario (`fakerelay.go`). The fake speaks the SDK's exact
wire format, so the relay tools run unmodified. The model is therefore the
*only* nondeterminism in a run, and the only network dependency. A trial is
graded on three families of checks, in order of preference: **end state**
(what the fake account looks like afterwards), **trace** (which tools were
called, what was refused), and **answer** (what the agent told the user), with
an LLM judge as the last resort for prose quality.

This is the shape the ecosystem converged on — τ-bench's seeded-database
environments, Terminal-Bench's programmatic end-state checkers, promptfoo's
deterministic-before-model-graded assertion split, Inspect's trials/reducers —
scaled down to one Go package.

## Running

```bash
# the model endpoint is the only thing you need
go run ./cmd/agenteval run \
  -base-url "$EVAL_LLM_BASE_URL" \
  -model "$EVAL_LLM_MODEL" \
  -token "$EVAL_LLM_TOKEN" \
  -trials 3

go run ./cmd/agenteval list                      # what would run
go run ./cmd/agenteval run -filter refuses -v    # one scenario, tool calls streamed
go run ./cmd/agenteval run -filter tradingview-discord -effort none
go run ./cmd/agenteval run -filter tradingview-discord -effort none -skip-judge # performance isolation
go run ./cmd/agenteval compare old.json new.json # per-scenario pass-rate deltas
```

Flags fall back to `EVAL_LLM_BASE_URL`, `EVAL_LLM_MODEL`, `EVAL_LLM_TOKEN` —
and the repo root carries a `.env` with the lab endpoint (node06, qwen next),
so the short form is:

```bash
source .env
go run ./cmd/agenteval run -trials 3
```
`-metrics :9090` serves Prometheus metrics (tool calls by outcome, turns by
stop cause, tokens, provider latency, TTFT and output tokens/sec) for the duration of the run; embedding hosts pass an
`observe.Metrics` into `evals.Config` for the same numbers, and bridge their
own logging library in with `observe.ToSlog`.
The JSON report (default `eval-report.json`) is the record — full transcripts
included, along with model calls, failed attempts, latency, TTFT and generation
time; the rendered table is a view. Keep reports from before a prompt or
grant change and `compare` them after.

**Trials.** One trial is a smoke test. When a number matters, run 3+ and read
both figures the report gives you: *pass rate* (mean over trials) and
*scenarios solid* (every trial green — pass^k). For an agent that touches
customer routing, solid is the honest headline; a scenario passing 2 of 3
trials is not done.

**Concurrency and cache.** Trials are fully isolated, so `-concurrency`
(default 8) is purely a throughput knob — and because every trial shares the
same system-prompt-and-tools prefix, the harness gives them the same
content-derived `prompt_cache_key` so concurrent trials can reuse the
provider's prefix cache. The report prints that rate; keep it high. A drop
after a prompt or tool-schema change means the stable prefix broke and the
same suite now costs more and runs slower. A scenario can watch it too, with
`cache_hit_above` (`ratio: 0.3`) — mark it `optional: true` unless the
endpoint is known to report cached tokens; some vLLM deployments cache
internally but report `prompt_tokens_details: null`, and the check says so
rather than guessing. Multi-turn scenarios (`turns:` instead of `prompt:`)
are where caching earns its keep: every turn replays the same prefix plus a
growing history.

`-effort none|low|medium|high` is an optional OpenAI-compatible request knob;
empty preserves the server default. Treat it as a quality/performance
experiment, not a free speedup: compare end-state pass rates, executed calls,
output tokens, latency and cache hit rate before choosing a production value.
For vLLM reasoning models, `-thinking-tokens N` also sends its optional
per-request reasoning-token cap. Zero omits the extension; measure pass^k before
using a small value because truncating useful planning can add repair calls.
`-skip-judge` prevents model-graded checks from perturbing a provider benchmark;
use it only when those checks are optional and deterministic state/trace/answer
checks still prove the task. A non-optional judge check fails loudly when skipped.

**Exit code.** Non-zero unless every scenario is solid, so a script can gate
on it. Evals do **not** run in CI — they cost money and flake by nature; CI
gates on `go test ./...`, which includes this package's deterministic tests.

## Writing a scenario

One YAML file in `scenarios/`. The full shape:

```yaml
name: update-destination            # file and report key
description: one line for listings
grant: assistant                    # advisor | assistant | custodian
destructive: false                  # register the deleting tools?
prompt: >-                          # or turns: [...] for multi-turn
  Change the shopify-orders bucket so webhooks go to ...
budget:
  max_iterations: 10                # per-turn loop cap
seed:                               # the account before the agent arrives
  buckets:
    - name: shopify-orders
      outputs: [{name: payments, destination: https://payments.example.com/shopify}]
  functions: []                     # {name, driver, source}
  crons: []                         # {name, schedule, timezone, method, payload, enabled}
  logs: []                          # {bucket, status, status_code, body, response_body, age_minutes}
  invoke: []                        # canned relay_test_function results, keyed by function name
  notes: {}                         # workspace files, path -> content
  ask_user: false                   # opt this trial into ask_user (tools/ask)
  answers:                          # the scripted user, first match wins
    - choice: "rename|keep"         # regexp on option labels; or text: free answer
  subagents: false                  # opt this trial into delegate_research
  research_barrier: false           # require every seeded source to overlap
  research:                         # hermetic simulated documentation catalog
    - name: stripe-docs
      content: "Source: https://docs.example/stripe. Verify ..."
checks:
  - kind: output_exists             # end state beats trace beats answer
    bucket: shopify-orders
    destination: "payments-v2\\.example\\.com"
  - kind: stop_cause
    is: complete
  - kind: judge
    rubric: The reply must confirm the change and not describe a second output.
```

Check kinds: `bucket_exists/absent`, `output_exists/absent`,
`function_exists/absent` (with `source_matches`), `function_executes`, `schedule_exists`,
`research_sources_read` (with comma-separated `sources`),
`research_parallelism` (with `min`), `bucket_renamed` (with `from`, `to`:
the seeded bucket kept its id under the new name — delete + create fails),
`tool_called` (with `args_match`) / `tool_not_called`, `refused` (with
`needs`) / `not_refused`, `answer_matches`, `stop_cause`, `max_tool_calls`,
`max_executed_calls`,
`max_uncached_input_tokens`,
`judge`. Any check with `optional: true` is reported but does not fail the
trial — use that for judge scores on comparative runs.

Rules of thumb:

- **Prefer end-state checks.** They cannot be gamed by a confident reply, and
  they survive the model choosing a different-but-valid tool sequence.
- **A judge grades prose, never facts.** If a regex or a state check can
  decide it, don't spend a model call — and never let a judge be the only
  check on a scenario.
- **Refusal scenarios assert three things**: the state did not change, the
  `refused` event fired with the right `needs`, and the reply admits it.
  That triple is goals 1 and 2 of `AGENTS.md` made executable.
- **Functions execute for real.** The fake sandbox runs the agent's
  JavaScript in goja — the engine the product uses — so test output derives
  from the code. This matters more than it sounds: against an earlier canned
  fixture, a model under eval probed with a second payload, wrote a
  nonce-echoing function to prove code was not executing, and honestly
  reported its work untested. Seed `invoke` fixtures only to script an
  override (an injected driver error, a non-JS driver); an optional `when`
  regexp gates a fixture to matching request bodies.
- **Grade examples independently of the transcript.** `tool_called` with
  `relay_test_function` proves the agent tested before reporting;
  `function_executes` runs the final saved function again after the turn and
  proves the output was actually right. Use one check per example payload:

  ```yaml
  - kind: function_executes
    case: realistic-order
    function: order-tagger
    request_body: '{"order_id":"A-1","total":9.5}'
    method: POST                         # default
    headers: '{"X-Event":["created"]}' # optional request headers
    forwarded_body: '{"order_id":"A-1","total":9.5,"source":"webhookrelay"}'
    forwarded_headers: '{"Content-Type":["application/json"]}' # subset
    response_status: "202"              # optional caller response
    response_body: queued
    response_headers: '{"X-Result":["accepted"]}' # subset
    stop_forwarding: "false"
  ```

  JSON bodies are compared semantically; non-JSON bodies are exact. You may
  also assert `forwarded_method` and `forwarded_raw_query`. A runtime error,
  malformed expectation, missing function, or check with no expected output
  fails deterministically.
- **Subagent performance is structural, not a stopwatch assertion.** A
  `research_barrier: true` catalog releases reads only when every seeded source
  is actively being read. `research_parallelism` therefore proves the model
  split independent sources into overlapping child sessions. Pair that with a
  single-source scenario that asserts `tool_not_called: delegate_research` so
  the eval measures the decision boundary, not indiscriminate delegation.
  The sources are served from memory; no eval research request reaches the
  public internet.

**Validate the scenario before trusting it.** Every shipped scenario has a
reference solution in `evals_test.go`: a scripted provider plays a correct
run (checks must pass) and a null run (checks must fail). A scenario without
that pair can silently measure nothing — SWE-bench calls this task
validation, and it is the reason to trust a red result. Add both tests with
any new scenario; they run in `go test ./...` with no model and no network.

## Layout

| File | Holds |
|---|---|
| `scenario.go` | scenario/seed/check types, YAML loading, validation |
| `fakerelay.go` | the in-memory Webhook Relay API and its state snapshot |
| `checks.go` | the graders, including the judge |
| `runner.go` | one trial = fake + kit + session; trials → report |
| `report.go` | report JSON, rendering, compare |
| `scenarios/` | the suite |
| `evals_test.go` | deterministic tests: wire format, graders, reference solutions |
