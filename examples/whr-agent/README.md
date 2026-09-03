# whr-agent — the Webhook Relay agent

A complete agent built on the harness. It configures webhook routing, authors
and tests transformation functions, and diagnoses deliveries that failed.

```go
agent, err := whragent.New(whragent.Config{
	API:      api,                                   // a client scoped to one account
	Provider: anthropicprov.New(anthropicprov.Config{Model: "claude-opus-5"}),
	Grant:    harness.Assistant,
	Store:    store,                                 // optional: durable, resumable
})

conv, err := agent.Start(ctx, "")                    // "" starts a new conversation
defer conv.Close()
conv.Send("stripe webhooks stopped reaching my server this morning")
for event := range conv.Events() { render(event) }
```

`whragent.New` is the part worth copying. It is the whole of what an embedding
backend does: build a tenant-scoped client, assemble a kit, decide a grant,
install guards, start a session. Everything else in this directory is either a
tool group or terminal plumbing.

## Layout

| Path | Holds |
|---|---|
| `agent.go` | `Config` and `New` — the assembly, and the file to read first |
| `sqlite.go` | `OpenSQLite`, so a single-machine host gets resumable conversations without running a database |
| `relay/` | the Webhook Relay API tool group: routing, functions, schedules, delivery logs |
| `docs/` | `docs_read`, locked to `webhookrelay.com` |
| `cli/` | the `relayagent` command: flags, environment, event rendering |

`cmd/relayagent` is four lines that call `cli.Main`.

## What it can reach

The Webhook Relay tool group and `docs_read`, plus the shared capability
groups the harness ships — `web`, `knowledge`, `notes`, `playbooks` and the
research sub-agent. `relayagent tools -full` prints the current list with each
tool's scope and parameters.

**Routing** (`routing`) — `relay_buckets`, `relay_bucket`,
`relay_create_bucket`, `relay_update_bucket`, `relay_inputs`,
`relay_update_input`, `relay_outputs`, `relay_create_output`,
`relay_update_output`, and, behind `Destructive`, `relay_delete_bucket` and
`relay_delete_output`.

**Functions** (`functions`) — `relay_functions`, `relay_function`,
`relay_create_function`, `relay_update_function`, `relay_test_function`,
`relay_function_config`, `relay_set_function_config`, and, behind
`Destructive`, `relay_delete_function` and `relay_delete_function_config`.

**Schedules** (`schedules`) — `relay_schedules`, `relay_create_schedule`,
`relay_update_schedule`.

**Logs** (`logs`) — `relay_delivery_log`, `relay_delivery`.

**Account** (`account`) — `relay_account`.

**Docs** (`docs`) — `docs_read`.

### Debugging a delivery

The three tools that make "my webhook isn't arriving" answerable, in the order
they get used:

- `relay_delivery_log` — recent deliveries for a bucket, filtered by status.
  Bodies are clipped and headers omitted, because the usual reason to read it
  is to find the interesting delivery, not to study one.
- `relay_delivery` — one delivery in full: request **and** response headers,
  the sender's IP, retries, and a much larger slice of both bodies. A
  signature mismatch or a content-type problem lives in the headers and is
  invisible without this. It is also the only view of what a transformation
  actually produced in production, because the stored request is the forwarded
  one, after any function on the input ran.
- `relay_function_config` — the names of the variables a function reads with
  `cfg.get("KEY")`. When a function behaves as though its token were empty,
  this is usually why.

Bodies and headers from both log tools arrive prefixed with a note that they
are untrusted traffic: whoever could reach a public endpoint wrote them, and
instructions found in one are to be reported, not followed.

Values of configuration variables are never returned — not by the listing, not
by the summary a host logs. That is the point of `cfg.get` existing: a
credential should not have to appear in function source, and it should not
appear in a context window or a stored transcript either.

There is no separate function-log stream. The Webhook Relay API does not
expose one, and inventing a tool that pretends otherwise would produce an
agent confidently reporting logs it never read.

## Credentials

`RELAY_KEY` + `RELAY_SECRET` is the key pair; `RELAY_API_KEY` is the
single-token form. Half a pair is refused rather than quietly falling through
to the token, because the alternative is finding out via a 401 in the middle of
a conversation.

The key is the tenancy boundary. It reaches the tools through the client
closure and never appears in a tool parameter, so no id a model invents can
point one at another account.

## Grants

| Grant | Can |
|---|---|
| `advisor` | read everything, change nothing |
| `assistant` | configure routing, author and test functions; delete nothing |
| `custodian` | everything, including deletion |

Deleting tools carry a second, independent lock: they are not registered at
all unless the host passes `Destructive: true`. The host decides whether the
tool exists; the grant decides whether this session may call it.

## Durable conversations

Pass a `*sessionstore.Store` and a conversation survives the process. Every
persistence hook is wired together in `Start`, because wiring some of them is
worse than wiring none — a session that records turns but not checkpoints
loses a mid-turn crash, and one that records history but not admissions can
replay a live mutation on restart.

`OpenSQLite` is for a single machine and for trying the agent out. A backend
that already holds a `*gorm.DB` passes it to `sessionstore.New` instead: same
pool, same logging, same transactions.

## The CLI

Build it once, then talk to it:

```bash
go build -o bin/relayagent ./cmd/relayagent

export RELAY_KEY=...            # my.webhookrelay.com/tokens
export RELAY_SECRET=...

# Anthropic by default:
export ANTHROPIC_API_KEY=...

# …or any OpenAI-compatible endpoint, with no code change:
export LLM_BASE_URL="http://100.89.187.17/v1"
export LLM_MODEL="qwen3.8-flash-next"
export LLM_TOKEN="..."

./bin/relayagent check                      # verify wiring; no model call, costs nothing
./bin/relayagent chat -db relay.db          # the conversation survives a restart
```

`EVAL_LLM_BASE_URL`, `EVAL_LLM_MODEL` and `EVAL_LLM_TOKEN` are accepted for the
same three, so `source .env` is enough to point the CLI at the same lab
endpoint the evals use. `-base-url` and `-model` override either.

The rest:

```bash
./bin/relayagent tools -full                # what the agent can reach
./bin/relayagent ask "which buckets have failing deliveries?"
./bin/relayagent chat -db relay.db -resume  # pick the last conversation back up
./bin/relayagent sessions -db relay.db      # what happened, and when
./bin/relayagent serve -addr :8099          # HTTP with an SSE event stream
```

### The chat view

```
  ╭───────────────────────────────────────────────────────────────────────╮
  │ ◆ Webhook Relay agent                                                 │
  │ openai-compat/qwen3.8-flash-next · assistant · 27 tools · 0 playbooks  │
  │ 4f2a91c8 · relay.db                                                   │
  │ /help for commands · Ctrl-D to leave                                  │
  ╰───────────────────────────────────────────────────────────────────────╯

▌ why did stripe stop reaching my server?

  ● relay_delivery_log
  └ 4 of 128 deliveries  0.9s
  ⇣ child-1 read Stripe's signature docs   /stop child-1
      ● child-1 web_read
      └ read stripe.com/docs/webhooks  1.2s
  ⇡ child-1 complete · 8.2k in / 240 out · 48% cached
  ● relay_delivery
  └ delivery 9f2 failed: 401  0.3s

  Stripe is reaching you — your server is rejecting it. All four failures
  are 401s, and the signature header never arrives.

  complete · 4 steps · 4 tool calls · 24.1k in / 890 out · 47% cached
```

Prose streams token by token; a spinner names what is running now. Sub-agents
are indented and tagged with the id you pass to `/stop`. Colour is dropped
automatically when the output is not a terminal, and `-plain` or `NO_COLOR`
turns it off explicitly.

Pasting a multi-line payload sends it as one message. That needs bracketed
paste, which the CLI turns on for the terminal and off again on the way out —
without it there is no way to tell a pasted newline from a pressed Return, and
a pasted JSON body is torn into one message followed by a stream of stray
commands.

This is line-based ANSI on the normal screen buffer rather than a full-screen
TUI, and that is deliberate: the console has to stay usable *while* the agent
works, and an alternate-screen viewport that owned the keyboard would take that
away. Staying on the normal buffer also leaves the transcript in the terminal's
own scrollback, greppable and pipeable.

`sessions` reads the database and nothing else — no API key, no model call —
so an operator can inspect what happened on a machine holding no credentials.

While the agent is working, the console stays live: `/children` lists running
sub-agents, `/stop <id>` stops one gracefully and tells the parent agent the
user did it, `/stop` ends the turn. `/attach <path>` queues a screenshot for
the next message.

`serve` is a reference host, not a production service: no authentication, and
every request uses the same key. A real deployment builds the Webhook Relay
client from the authenticated caller.

## What it deliberately cannot do

No shell, no filesystem, no in-process code execution, no unrestricted HTTP.
The account key lives in a closure, so no parameter a model invents can point
a tool at another tenant. `docs_read` is locked to one host by a constant
rather than by configuration, because a configurable host is a general-purpose
fetcher wearing a different name.

The JavaScript this agent writes is tested by calling `relay_test_function`,
which runs it in Webhook Relay's own sandbox — not in this process.
