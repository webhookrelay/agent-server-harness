---
name: testing-the-harness
description: >-
  Write and review tests for the Webhook Relay agent harness. Covers what
  belongs in a test and what does not, the fake LLM provider for driving the
  turn loop, running tools through the kit rather than calling Invoke directly,
  testing grants and refusals, workspace quotas, SSRF rejection, and how to test
  agent behaviour that depends on a model without calling one. Use when adding
  tests, when a change has none, or when reviewing test coverage on a pull
  request. Triggers: "write a test", "test this tool", "how do I test the
  loop", "fake provider", "test coverage", "this PR has no tests", "test the
  agent".
---

# Testing the harness

`go test ./...` — no internet, no credentials. (The `evals` package spins up
loopback httptest servers; nothing leaves the machine.)

There is a second tier: `cmd/relayeval` runs a real model against scripted
scenarios and a fake Relay API. That is QA for the prompt and the tools'
`Purpose` lines, not a test suite — it costs money, it flakes by nature, and
it never gates CI. This skill covers the deterministic tier; `evals/README.md`
covers the other. One rule spans both: every eval scenario ships a scripted
reference solution *in this tier* proving its checks can pass and can fail.

## The rule: test what this code decides

> If this test failed, would it mean **we** broke a rule, or that **someone
> else's software** changed?

Only the first belongs here.

**Test** — grant partitioning, shortfall precision, refusal surfacing, budget
enforcement, truncation handling, panic containment, workspace quotas and origin
rules, path normalisation, SSRF rejection, docs host-locking, schema rendering,
the presets nesting.

**Do not test** — that the Webhook Relay API returns a bucket, that the
Anthropic SDK serialises a tool call, that `net.ParseCIDR` parses CIDRs. Those
failures are somebody else's problem, and duplicating them produces tests that
break on an upgrade without telling you anything about your own behaviour.

The heavy seams are faked: no test in this repo makes a network call.

## Running a tool: go through the kit

Call `Kit.Run`, not `tool.Invoke`. The scope check, guard chain and panic
containment are part of what you are testing.

```go
func call(t *testing.T, w *Workspace, tool string, args any, grant harness.Grant) harness.Output {
	t.Helper()
	kit, err := harness.NewKit(Tools(w))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return kit.Run(context.Background(), harness.Call{Tool: tool, Args: raw, Grant: grant})
}
```

Every package that has tools has a helper like this. Copy it.

### Assert the scope explicitly

The most valuable test on a new tool is two lines:

```go
if out := call(t, tool, args, harness.Advisor); !out.Refused {
    t.Fatal("an advisor grant was allowed to change routing")
}
if out := call(t, tool, args, harness.Assistant); out.Refused {
    t.Fatal("an assistant grant was refused a routing change")
}
```

This catches the failure mode nothing else does: someone widening a tool's
access while fixing something unrelated.

## Start with the conformance suites

`harnesstest` ships generic, testify-based suites — the pattern pi uses:
validation lives next to the interface, hosts run it against their wiring.

```go
suite.Run(t, &harnesstest.KitSuite{Kit: myKit})     // tools well-formed, refusals precise
suite.Run(t, &harnesstest.LoopSuite{Guards: myGuards}) // loop invariants survive the chain
```

`wiring_suite_test.go` runs both against this repo's own assembly. Add a tool
group or a guard? Run the suites first; write bespoke tests only for what they
cannot know about your tools. New test code uses testify (`require`, `suite`).

## Driving the turn loop: the fake provider

`harnesstest.Script` is the exported scripted provider — use it in new tests.
`session_test.go` has the older internal `fakeProvider` that replays a
scripted sequence of turns and records every request it was sent. That recording is where most of the
value is — it lets you assert on **what the loop sent back to the model**, which
is the part that is easy to get subtly wrong.

```go
prov := &fakeProvider{turns: []*llm.Response{
    toolTurn("call-1", "reader", `{}`),
    textTurn("the answer"),
}}
events := runTurn(t, Setup{Provider: prov, Kit: mustKit(t, reader), Grant: Advisor},
    DefaultBudget(), "look something up")

// All results for one assistant turn must arrive in a single user message.
second := prov.seen[1]
last := second.Messages[len(second.Messages)-1]
if last.Role != llm.RoleUser || len(last.ToolResults) != 1 {
    t.Fatalf("tool result was not returned as a single user message: %+v", last)
}
```

Helpers already there: `textTurn`, `toolTurn`, `runTurn`, `hasType`,
`hasTextContaining`, `advertises`, `lastEvent`, `types`.

To script a specific stop reason, build the turn and override it:

```go
truncated := toolTurn("call-1", "reader", `{"ref":"acme-pro`)
truncated.StopReason = llm.StopMaxTokens
```

## Testing agent *behaviour* without a model

You cannot assert that the model will make good choices. You can assert the
machinery that shapes those choices:

| Behaviour you care about | What to assert instead |
|---|---|
| The agent won't try forbidden things | `Kit.Available(grant)` excludes them |
| It gets told why it was refused | The refusal body names the missing access |
| It can recover after approval | `Widen` then check the next request advertises the tool |
| It won't act on a truncated call | The tool's `Invoke` never ran |
| It won't claim success it didn't have | `StopCause` is not `Complete`, and the text says so |
| It picks the right tool | `Purpose` length and parameter descriptions (a proxy, but a real one) |

`TestWidenMakesARefusedToolAvailable` is the pattern for a multi-turn
assertion: drive one turn, act on the session, drive another.

## Table tests for validation

Path cleaning, URL validation, schema rendering — anything with many small
cases.

```go
for _, raw := range []string{
    "http://localhost:8080/admin",
    "http://169.254.169.254/latest/meta-data/",
    "http://[::ffff:127.0.0.1]/",
    "file:///etc/passwd",
} {
    if _, err := ValidateURL(raw); err == nil {
        t.Errorf("%s was permitted", raw)
    }
}
```

Include the allow cases. The blocklist test that only checks rejections passed
for a while against a rule that blocked *everything* — see below.

## The bug this suite already caught

`TestValidateURLAllowsPublicDestinations` failed on `https://1.1.1.1/`. Go's
`net.ParseCIDR("::ffff:0:0/96")` collapses to `0.0.0.0/0`, so an
IPv4-mapped-IPv6 entry in the SSRF blocklist silently blocked every address.
`web_read` would have been dead in production and every rejection test would
still have passed.

**Every negative test needs its positive counterpart.** A rule that rejects
everything satisfies every "must reject" case you write.

## Costly-to-fake seams

Some behaviour is worth a test even though it needs a real object. Build the
real thing with a dummy credential — nothing dials until a tool runs:

```go
api, err := webhookrelay.NewWithAPIKey("sk-test", webhookrelay.WithHTTPClient(&http.Client{}))
```

`wiring_smoke_test.go` uses this to assemble the entire kit and assert the
presets partition it. That test is cheap and catches duplicate tool names, a
missing Purpose, and a tool that landed in the wrong grant.

## What a new tool's tests should cover

1. **The scope** — refused under a narrower grant, allowed under the right one.
2. **Bad arguments** — a `Problem` that says what to do next, not a bare error.
3. **The projection** — no credentials in the body, if the SDK type has any.
4. **Anything you clip or window** — that the model is told what was left out.

Four tests, none of which need a network.

## What a change to the loop should cover

Loop changes are the ones that break quietly. Add an assertion on `prov.seen` —
what the model was actually sent — not only on the emitted events.

## Conventions

- Test names read as a claim: `TestAssistantCannotDelete`,
  `TestAgentCannotOverwriteHostContent`.
- The failure message says what broke in product terms, not which value
  mismatched: `"an advisor grant was allowed to change routing"`.
- A comment above the test explains *why the rule exists*, when it is not
  obvious. `TestPlusDoesNotMutateReceiver` has one, because "an elevation in one
  session leaks into another" is not visible from the test body.
- No `time.Sleep`. Use `t.Context()`, channels, or a bounded `LimitDuration`.

Read `_examples/patterns_test.go` for the copyable versions. The underscore
keeps it out of the Go build and out of `playbooks.Load`.
