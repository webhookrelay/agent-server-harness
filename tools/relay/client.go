// Package relay exposes the Webhook Relay API to the agent.
//
// Every tool here closes over a *webhookrelay.API that the host built for one
// account. The agent cannot name an account, switch accounts, or widen its
// reach by argument, because account identity lives in the closure and never
// appears in a tool's parameters.
package relay

import (
	"context"
	"time"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// DefaultHTTPTimeout bounds a single API call. It is the real ceiling on a
// leaked request: the SDK's methods take no context, so cancelling a turn frees
// the caller but not the request already in flight.
const DefaultHTTPTimeout = 30 * time.Second

// await runs a context-unaware SDK method and returns as soon as ctx is done.
//
// TODO(sdk-context): webhookrelay-go's methods do not accept a context. Add
// ctx-aware variants upstream and delete this shim; until then a cancelled turn
// leaves the HTTP request running until the client's own timeout fires.
func await[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type settled struct {
		value T
		err   error
	}
	done := make(chan settled, 1)
	go func() {
		value, err := fn()
		done <- settled{value, err}
	}()
	select {
	case s := <-done:
		return s.value, s.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// awaitErr is await for a method that returns only an error.
func awaitErr(ctx context.Context, fn func() error) error {
	_, err := await(ctx, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

// Options configure the tool group.
type Options struct {
	// Destructive registers the deleting tools. They still require a grant that
	// permits Drop, so this is a second, independent opt-in: a host that never
	// wants deletion available leaves it false and the tools do not exist.
	Destructive bool
}

// Tools returns the Webhook Relay tool group for one account's client.
func Tools(api *webhookrelay.API, opts Options) []harness.Tool {
	tools := []harness.Tool{
		accountInfo(api),
		listBuckets(api),
		getBucket(api),
		createBucket(api),
		updateBucket(api),
		listInputs(api),
		updateInput(api),
		listOutputs(api),
		createOutput(api),
		updateOutput(api),
		listFunctions(api),
		getFunction(api),
		createFunction(api),
		updateFunction(api),
		invokeFunction(api),
		listSchedules(api),
		createSchedule(api),
		updateSchedule(api),
		deliveryLog(api),
	}
	if opts.Destructive {
		tools = append(tools, deleteBucket(api), deleteOutput(api), deleteFunction(api))
	}
	return tools
}

// see, change, run and drop name the scopes used across this package, so a
// reader can see a tool's reach on one line of its declaration.
func see(d harness.Domain) harness.Scope    { return harness.Need(d, harness.See) }
func change(d harness.Domain) harness.Scope { return harness.Need(d, harness.Change) }
func run(d harness.Domain) harness.Scope    { return harness.Need(d, harness.Run) }
func drop(d harness.Domain) harness.Scope   { return harness.Need(d, harness.Drop) }

// failed renders an SDK error as something the model can act on, rather than a
// Go error string it will read out to the user verbatim.
func failed(action string, err error) harness.Output {
	return harness.Problem(
		"Could not %s: %v. If you passed a name or ID, list the resource first and "+
			"check it exists.", action, err).
		As("%s failed", action)
}
