// Package harness runs an LLM agent inside a Go backend, as a goroutine,
// holding no capability its host did not construct — no shell, and no
// filesystem or code execution unless the host wires in the opt-in tool
// packages that provide them.
//
// # Why it is shaped this way
//
// A goroutine cannot be sandboxed. It shares the process address space, the
// file descriptors and the network of whatever is hosting it, so the OS-level
// isolation a desktop coding agent relies on — seatbelt, landlock, bwrap — buys
// nothing here. Safety comes from the other direction: the agent is never
// handed a primitive that could do damage. Every capability is an object a host
// constructed and scoped before the agent existed.
//
// # The harness types
//
//   - [Tool] is one named operation. Look at what [Invoke] does not receive: no
//     path, no working directory, no command runner, no account identifier. A
//     tool reaches the world only through what its constructor captured.
//   - [Scope] is a [Domain] plus an [Access] mask — "routing:change". Each tool
//     declares exactly one, which keeps a tool inside one area of the product.
//   - [Grant] is what a session may do: one access mask per domain. Grants are
//     values, so widening one produces a new grant and an elevation in one
//     session cannot leak into another.
//   - [Kit] is the assembled set of tools a session runs against. [Kit.Run] is
//     the only path by which a tool executes: it resolves the tool, runs the
//     [Guard] chain, checks the grant, and contains panics.
//   - [Guard] is host-installed middleware around every run — [AskFirst],
//     [Restrict], [LimitDuration], [LimitOutput], [Record]. The grant check is
//     not a guard; it lives inside [Kit.Run] so a host cannot omit it.
//   - [Session] is one conversation — a goroutine with an input channel and an
//     [Event] stream, bounded by a [Budget] and recovered on panic.
//   - [Budget] bounds a session — iterations, wall clock, tokens, repeated
//     identical calls — and exhaustion surfaces as a [StopCause], never as
//     silent success.
//
// # Refusal is a first-class outcome
//
// When a grant does not cover a tool, the call is refused rather than failed,
// and the refusal names exactly the access that was missing. A host can turn
// that into a specific question for the user and call [Session.Widen] on yes,
// which applies for the rest of the conversation — including the tool list the
// model is shown, so the agent stops planning around a limit that has lifted.
// For a one-call decision, install the [AskFirst] guard instead.
//
// # Wiring
//
//	api, _ := webhookrelay.NewWithAPIKey(tenant.APIKey)   // scoped to one tenant
//	kit, _ := harness.NewKit(
//	    relaytools.Tools(api, relaytools.Options{}),
//	    docstools.Tools(docstools.Options{}),
//	    workspace.Tools(notes),
//	    playbooks.Tools(),
//	)
//	kit = kit.Guarded(harness.LimitDuration(30*time.Second), harness.Record(audit))
//
//	session, _ := harness.NewSession(ctx, harness.Setup{
//	    Provider: provider,
//	    Kit:      kit,
//	    Grant:    harness.Assistant,
//	    Prompt:   harness.BuildPrompt(harness.Brief{Grant: harness.Assistant}),
//	}, harness.DefaultBudget())
//	defer session.Close()
//
// That tenant-scoped client, built per request from the authenticated caller,
// is the security model. Everything else enforces it.
//
// See PLAN.md for the design rationale and README.md for the command line.
package harness
