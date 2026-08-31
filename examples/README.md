# examples

Complete agents built on the harness.

The harness itself knows about tools, grants, sessions and budgets, and
nothing about any product. An example is where product knowledge lives: which
API to call, what the agent is for, what it must not do, and how a host wires
the two together. Each one is a working program, not a snippet.

| Example | What it is |
|---|---|
| [`whr-agent`](whr-agent/) | The Webhook Relay agent: configures routing, authors and tests transformation functions, and diagnoses failed deliveries. Includes its two Webhook Relay tool groups, a CLI, and SQLite-backed resumable conversations. |

## Why the product tools live here

`relay` and `docs` used to sit under `tools/`, next to `web`, `fs` and
`codemode`. They do not belong there: `web` will serve any agent, `relay`
answers to one company's API. Keeping them apart is what stops the harness
from acquiring a favourite product, and it is the same split that keeps
`evalkit` generic while `evals` is Webhook Relay's.

The test for whether something belongs in the core: could a second, unrelated
product take it as a dependency? If not, it is an example.

## Copying one

Start from the example's assembly function — `whragent.New` — rather than its
CLI. The assembly is what an embedding backend does; the CLI is terminal
plumbing that a backend replaces with its own HTTP handlers.
