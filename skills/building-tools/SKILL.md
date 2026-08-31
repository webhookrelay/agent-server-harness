---
name: building-tools
description: >-
  Add a tool to the Webhook Relay agent harness, or change an existing one.
  Covers the Tool struct, choosing the right scope, the Params builder, Output
  constructors, shaping API responses so they do not flood the model's context,
  writing a Purpose the model can act on, and registering the tool in a group.
  Use whenever you are adding a capability to the agent, wrapping an API
  endpoint as a tool, fixing a tool the model keeps misusing, or reviewing a
  pull request that touches tools/. Triggers: "add a tool", "expose X to the
  agent", "the agent keeps calling the wrong tool", "wrap this endpoint",
  "new harness tool", "tool schema".
---

# Building a tool

A tool is one named operation the agent can perform. Five fields:

```go
harness.Tool{
    Name:    "relay_create_bucket",   // what the model calls
    Purpose: "...",                   // how the model decides to call it
    Params:  harness.Object(...),     // what it accepts
    Needs:   harness.Need(harness.DomainRouting, harness.Change),
    Invoke:  func(ctx context.Context, args json.RawMessage) (harness.Output, error) { ... },
}
```

`NewKit` rejects a tool missing any of Name, Purpose, Invoke or a valid Needs,
so a half-built tool fails at startup rather than at 3am.

## 1. Choose the scope first

`Needs` is a single `Scope`: one `Domain`, one `Access` mask.

| Domain | Holds |
|---|---|
| `routing` | buckets, inputs, outputs |
| `functions` | transformation code |
| `schedules` | recurring webhooks |
| `logs` | delivery history — customer traffic |
| `account` | plan, identity, limits |
| `docs` | official documentation |
| `web` | the open internet |
| `notes` | the agent's own workspace |
| `playbooks` | loaded skills |
| `memory` | tenant-scoped persistent facts and goals |
| `knowledge` | host-authorized cached reference catalogs |
| `agents` | permission to spend model calls on bounded child sessions |

Package-local capabilities may declare their own domains (`files` in
`tools/fs`, `code` in `tools/codemode`). Add a root domain only when it is a
host-wide operator decision shared outside one tool package.

| Access | Means |
|---|---|
| `See` | reads state, changes nothing |
| `Change` | creates or modifies |
| `Run` | causes a side effect without persisting state |
| `Drop` | destroys |

**One scope per tool is a hard constraint.** If your tool needs two domains it
is doing two things — split it. This is why `relay_create_output` looks up the
bucket by name inside the tool rather than taking a bucket ID and a separate
"resolve bucket" tool: the lookup is incidental to the operation, in the same
domain, so it stays inside.

`Run` exists apart from `Change` for one case: `relay_test_function` persists
nothing but executes customer code that can make outbound HTTP calls. If your
tool has a side effect with no state change, it is `Run`.

**Never widen an existing domain's meaning to fit a new tool.** If nothing fits,
read `expanding-capabilities` before inventing one.

## 2. Write the Purpose for a model, not a changelog

`Purpose` is the entire basis on which the model picks your tool. Reviewers
should push back on a thin one, and there is a test that fails under 40
characters.

Write it as guidance:

- **When to reach for it**, especially versus the neighbouring tool.
- **What to do with what comes back.**
- **What not to do.**

```go
// Bad — a label. The model cannot tell this from three other tools.
Purpose: "Lists webhook delivery logs."

// Good — routes between tools and says what the result is for.
Purpose: "Read recent deliveries for a bucket: what arrived, where it went, " +
    "the response status, retries and duration. Two uses. To diagnose 'my " +
    "webhook isn't arriving', filter by status failed and read the responses. " +
    "To learn a provider's real payload shape before writing a transformation, " +
    "read a received request — that beats guessing or searching the web, " +
    "because it is what this account actually receives.",
```

If the model keeps choosing the wrong tool, fix the Purpose before you touch
the system prompt. The prompt is shared; the Purpose is where per-tool routing
belongs.

## 3. Declare parameters with the field builders

```go
Params: harness.Object(
    harness.Text("ref", "The bucket name or ID.").Required(),
    harness.Number("limit", "How many to return, 1 to 50. Defaults to 10."),
    harness.Choice("driver", "Runtime. Use js unless the user asks for Lua.", "js", "lua"),
    harness.Flag("force", "Delete even if inputs or outputs are still attached."),
    harness.Dict("headers", "Optional request headers, as a flat name to value map."),
    harness.List("paths", "Paths to include.", "string"),
),

Params: harness.NoParams(),   // a tool that takes nothing
```

Every field needs a description — a test enforces it. Put defaults and ranges in
the description; the model reads it and will otherwise invent both.

**Prefer `Choice` over `Text` wherever the set is known.** It removes a whole
class of retry, and it is free.

## 4. Decode, act, shape

```go
Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
    a, err := harness.Decode[struct {
        Ref   string `json:"ref"`
        Force bool   `json:"force"`
    }](args)
    if err != nil {
        return harness.Problem("%v", err), nil
    }
    if a.Ref == "" {
        return harness.Problem("ref is required — call relay_buckets to find it"), nil
    }
    ...
}
```

Use a **pointer field** when "absent" and "zero" differ — a read-then-write
update needs `*string` to tell "clear the description" from "leave it alone".

### Never return the SDK type

API records carry credentials, unix timestamps and fully nested children.
Project them into a local shape:

```go
type bucketShape struct {
    ID      string        `json:"id"`
    Name    string        `json:"name"`
    Auth    string        `json:"auth,omitempty"`   // the label, not the secret
    Inputs  []inputShape  `json:"inputs,omitempty"`
}
```

This is not tidiness. `webhookrelay.Bucket` embeds `BucketAuth` with `Password`
and `Token`. Returning it puts customer credentials in the model's context and
in every transcript you keep.

**Cap anything unbounded.** Bodies, logs and page content get a `clip(s, n)`.
Three multi-megabyte payloads will fill a context window.

## 5. Return an Output, not an error

```go
harness.Say("Bucket acme is gone.")            // plain text
harness.Data(shape)                            // indented JSON
harness.Problem("Could not %s: %v", what, err) // the model should react
```

Chainable:

```go
harness.Data(shape).As("created bucket %s", b.Name)   // short line for the UI
harness.Data(shape).Plus("Now run relay_test_function before attaching it.")
```

**The `error` return means the harness itself failed** — the process could not
make the attempt. A tool that ran and produced a bad outcome returns
`Problem(...)` with a **nil error**, because that outcome is something the model
should read and recover from, not something that ends the conversation.

In practice almost every tool returns `nil` for the error. `Kit.Run` converts a
non-nil error into a Problem anyway; returning one just loses your wording.

### Make failures actionable

```go
// Bad — the model repeats it to the user and stops.
return harness.Problem("%v", err), nil

// Good — says what to do next.
return harness.Problem(
    "Could not %s: %v. If you passed a name or ID, list the resource first "+
    "and check it exists.", action, err), nil
```

`examples/whr-agent/relay/client.go` has a shared `failed(action, err)` for this.

### A failed *result* can still be a successful *call*

`relay_test_function` returns the execution report with `Failed = true` when the
customer's JavaScript raised. The call worked; the code did not. Marking it
failed is what makes the agent fix the code instead of moving on believing it
works.

## 6. Untrusted content gets a banner

Anything from outside — a fetched page, a delivery-log body, a seeded file —
carries the standard warning. Use the exact same wording as the existing ones;
one consistent phrase is easier for a model to learn than three variations.

```go
out := harness.Data(shapes)
out.Body = untrustedTraffic + out.Body
return out.As("%d deliveries", len(shapes)), nil
```

## 7. Register it

Add it to the group's `Tools()` function:

```go
func Tools(api *webhookrelay.API, opts Options) []harness.Tool {
    tools := []harness.Tool{ ..., yourTool(api) }
    if opts.Destructive {
        tools = append(tools, deleteBucket(api), ...)   // second, explicit opt-in
    }
    return tools
}
```

A deleting tool goes behind the `Destructive` flag **as well as** needing a
grant with `Drop`. Two independent locks: the host decides whether the tool
exists, the grant decides whether this session may use it.

## 8. Context and the SDK

Bind every SDK call to the tool's context, so a cancelled turn aborts the
request itself — its rate-limiter wait, retry backoff and the HTTP call:

```go
bucket, err := api.WithContext(ctx).GetBucket(a.Ref)
```

A bare `api.GetBucket(...)` still works but ignores cancellation until the
client timeout; there is no reason to ever write it in a tool.

## Checklist before you open the PR

- [ ] `Needs` is one scope, in the right domain, with the narrowest access.
- [ ] `Purpose` routes against neighbouring tools and says what to do with the result.
- [ ] Every parameter has a description; known sets use `Choice`.
- [ ] The result is a local shape, not the SDK type. No credentials in it.
- [ ] Unbounded strings are clipped.
- [ ] Failures return `Problem` with a nil error and say what to do next.
- [ ] Untrusted content carries the banner.
- [ ] Deleting tools are behind the `Destructive` option.
- [ ] SDK calls go through `api.WithContext(ctx)`.
- [ ] `go test ./...` passes — see `testing-the-harness`.

Read `_examples/tool.go` for a complete annotated tool, and
`_examples/tool_test.go` for the tests it should ship with. The underscore
keeps them out of the Go build and out of `playbooks.Load`.
