# Agent skills

Skills for agents and humans working **on** the harness — how to build a tool,
extend the system, test it, and keep it safe.

Canonical location. `.claude/skills` is a symlink here so Claude Code discovers
them; any skill-aware agent can read the `SKILL.md` files directly, and
`AGENTS.md` indexes them.

| Skill | Read it when |
|---|---|
| [`building-tools`](building-tools/SKILL.md) | Adding or changing a tool |
| [`expanding-capabilities`](expanding-capabilities/SKILL.md) | Adding a domain, a tool package, a guard, or a provider |
| [`testing-the-harness`](testing-the-harness/SKILL.md) | Writing tests, or reviewing a change that has none |
| [`harness-security`](harness-security/SKILL.md) | Anything touching `tools/`, `workspace/`, secrets, or tenancy |

Sample code lives in each skill's `_examples/`. The underscore keeps it out of
the Go build — Go tooling skips `_`-prefixed directories — and out of
`playbooks.Load`, which skips them for the same reason.

## Not to be confused with playbooks

These teach a developer to build the harness.

**Playbooks** are what the *running agent* loads at startup (`-playbooks`,
`PLAYBOOKS_DIR`) from
[github.com/webhookrelay/skills](https://github.com/webhookrelay/skills). They
teach the agent to drive the product: forwarding, transformations, tunnels,
schedules, inbound email.

Both use the `SKILL.md` format, which is why the distinction is worth stating.
Do not point `-playbooks` at this repository — the agent would load
instructions for building itself instead of instructions for helping a customer.
