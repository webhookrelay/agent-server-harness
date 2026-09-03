// Package relay exposes the Webhook Relay API to the agent.
//
// Every tool here closes over a *webhookrelay.API that the host built for one
// account. The agent cannot name an account, switch accounts, or widen its
// reach by argument, because account identity lives in the closure and never
// appears in a tool's parameters.
package relay

import (
	"strings"
	"time"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// DefaultHTTPTimeout bounds a single API call as a backstop. Every tool binds
// the call to its context via api.WithContext, so a cancelled turn aborts the
// request itself (including its rate-limiter wait and retry backoff); this
// timeout only matters when nothing cancelled the context.
const DefaultHTTPTimeout = 30 * time.Second

// Options configure the tool group.
type Options struct {
	// Destructive registers the deleting tools. They still require a grant that
	// permits Drop, so this is a second, independent opt-in: a host that never
	// wants deletion available leaves it false and the tools do not exist.
	Destructive bool

	// Connections registers the cloud tools: stored AWS/GCP/Azure credentials,
	// and the queue, topic, storage and chat routes built on them.
	//
	// Opt-in because a connection is standing access to the customer's own
	// cloud, which is a different kind of authority from moving webhooks around
	// inside the account — see DomainConnections. An account that uses none of
	// this pays nothing for it: eight tools stay out of the prompt.
	Connections bool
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
		listFunctionConfig(api),
		setFunctionConfig(api),
		listSchedules(api),
		createSchedule(api),
		updateSchedule(api),
		deliveryLog(api),
		deliveryDetail(api),
	}
	if opts.Connections {
		tools = append(tools,
			listConnections(api), saveConnection(api),
			listCloudRoutes(api), createCloudInput(api), createCloudOutput(api))
	}
	if opts.Destructive {
		tools = append(tools,
			deleteBucket(api), deleteOutput(api), deleteFunction(api),
			deleteFunctionConfig(api))
		if opts.Connections {
			tools = append(tools, deleteConnection(api),
				deleteCloudRoute(api, "input"), deleteCloudRoute(api, "output"))
		}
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
	if servedWebPage(err) {
		// The API answers some requests with the dashboard page rather than
		// JSON, so the SDK surfaces a parse error instead of a status. Two
		// causes: credentials it rejected, or an endpoint that does not serve
		// this credential type at all — /v1/user/info does not answer for a
		// key/secret pair. Neither is fixable by calling another tool, and
		// left alone the message reads as a missing resource, which sends the
		// agent hunting for something that was never the problem.
		return harness.Problem(
			"Could not %s: the API returned a web page instead of data. Either the "+
				"credentials were refused or this endpoint does not serve them. Either way "+
				"it is a host configuration problem you cannot fix by calling another tool: "+
				"say so, and carry on with what you can reach.", action).
			As("%s failed: not authenticated", action)
	}
	return harness.Problem(
		"Could not %s: %v. If you passed a name or ID, list the resource first and "+
			"check it exists.", action, err).
		As("%s failed", action)
}

// servedWebPage spots the HTML dashboard body. Matching on the parse error is
// unpleasant, but the alternative is telling the model to go and list things.
func servedWebPage(err error) bool {
	return err != nil && strings.Contains(err.Error(), "invalid character '<'")
}
