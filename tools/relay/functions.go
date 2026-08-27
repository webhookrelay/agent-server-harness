package relay

import (
	"context"
	"encoding/json"
	"strings"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// maxSourceBytes bounds function source. Real transformations run to tens of
// lines; anything near this limit is a model that has lost the thread, and
// catching it here is faster feedback than an API rejection.
const maxSourceBytes = 256 << 10

type functionShape struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Driver string `json:"driver"`
	Bytes  int64  `json:"bytes"`
	Source string `json:"source,omitempty"`
}

func shapeFunction(f *webhookrelay.Function, withSource bool) functionShape {
	out := functionShape{ID: f.ID, Name: f.Name, Driver: f.Driver, Bytes: f.PayloadSize}
	if withSource {
		out.Source = f.Payload
	}
	return out
}

const sourceGuidance = "The function source. Top-level statements, no wrapper. Read the " +
	"request with r.body / r.headers / r.method / r.path; rewrite it with r.setBody / " +
	"r.setHeader / r.setMethod / r.setPath; shape the reply with r.setResponseBody / " +
	"r.setResponseStatus; drop a request with r.stopForwarding(). Read stored secrets " +
	"with cfg.get(\"KEY\") — never hard-code a token."

func listFunctions(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_functions",
		Purpose: "List the transformation functions on the account, without their source. " +
			"Use relay_function to read one.",
		Params: harness.NoParams(),
		Needs:  see(harness.DomainFunctions),
		Invoke: func(ctx context.Context, _ json.RawMessage) (harness.Output, error) {
			fns, err := await(ctx, func() ([]*webhookrelay.Function, error) {
				return api.ListFunctions(&webhookrelay.FunctionListOptions{})
			})
			if err != nil {
				return failed("list functions", err), nil
			}
			shapes := make([]functionShape, 0, len(fns))
			for _, f := range fns {
				shapes = append(shapes, shapeFunction(f, false))
			}
			return harness.Data(shapes).As("%d functions", len(shapes)), nil
		},
	}
}

func getFunction(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name:    "relay_function",
		Purpose: "Read one transformation function, including its source code.",
		Params: harness.Object(
			harness.Text("ref", "The function name or ID.").Required(),
		),
		Needs: see(harness.DomainFunctions),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Ref string `json:"ref"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			fn, err := await(ctx, func() (*webhookrelay.Function, error) {
				return api.GetFunction(a.Ref)
			})
			if err != nil {
				return failed("get function "+a.Ref, err), nil
			}
			return harness.Data(shapeFunction(fn, true)).As("function %s", fn.Name), nil
		},
	}
}

func createFunction(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_create_function",
		Purpose: "Create a transformation function. This only stores the code — it does " +
			"nothing until you attach it to an input or an output. Run it with " +
			"relay_test_function before you attach it anywhere.",
		Params: harness.Object(
			harness.Text("name", "Short name, e.g. 'shopify-to-slack'.").Required(),
			harness.Text("source", sourceGuidance).Required(),
			harness.Choice("driver", "Runtime. Use js unless the user asks for Lua.", "js", "lua"),
		),
		Needs: change(harness.DomainFunctions),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Name   string `json:"name"`
				Source string `json:"source"`
				Driver string `json:"driver"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Name == "" || a.Source == "" {
				return harness.Problem("name and source are both required"), nil
			}
			if len(a.Source) > maxSourceBytes {
				return harness.Problem(
					"The source is %d bytes and the limit is %d. Simplify the function.",
					len(a.Source), maxSourceBytes), nil
			}
			driver := a.Driver
			if driver == "" {
				driver = "js"
			}
			fn, err := await(ctx, func() (*webhookrelay.Function, error) {
				return api.CreateFunction(&webhookrelay.CreateFunctionRequest{
					Name: a.Name, Driver: driver, Payload: strings.NewReader(a.Source),
				})
			})
			if err != nil {
				return failed("create function "+a.Name, err), nil
			}
			return harness.Data(shapeFunction(fn, false)).
				Plus("Now run relay_test_function against a request that looks like the "+
					"real payload, before attaching this to anything.").
				As("created function %s", fn.Name), nil
		},
	}
}

func updateFunction(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_update_function",
		Purpose: "Replace a function's source. This is how you fix a function after " +
			"relay_test_function showed it misbehaving.",
		Params: harness.Object(
			harness.Text("id", "The function ID or name.").Required(),
			harness.Text("source", sourceGuidance).Required(),
			harness.Text("name", "Optional new name."),
			harness.Choice("driver", "Optional runtime override.", "js", "lua"),
		),
		Needs: change(harness.DomainFunctions),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				ID     string `json:"id"`
				Source string `json:"source"`
				Name   string `json:"name"`
				Driver string `json:"driver"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.ID == "" || a.Source == "" {
				return harness.Problem("id and source are both required"), nil
			}
			if len(a.Source) > maxSourceBytes {
				return harness.Problem("The source is %d bytes and the limit is %d.",
					len(a.Source), maxSourceBytes), nil
			}
			current, err := await(ctx, func() (*webhookrelay.Function, error) {
				return api.GetFunction(a.ID)
			})
			if err != nil {
				return failed("get function "+a.ID, err), nil
			}
			name, driver := a.Name, a.Driver
			if name == "" {
				name = current.Name
			}
			if driver == "" {
				driver = current.Driver
			}
			fn, err := await(ctx, func() (*webhookrelay.Function, error) {
				return api.UpdateFunction(&webhookrelay.UpdateFunctionRequest{
					ID: current.ID, Name: name, Driver: driver,
					Payload: strings.NewReader(a.Source),
				})
			})
			if err != nil {
				return failed("update function "+a.ID, err), nil
			}
			return harness.Data(shapeFunction(fn, false)).As("updated function %s", fn.Name), nil
		},
	}
}

// testResult is the projection of an execution the model reads. The API returns
// bodies as byte slices; rendering them as text is what makes the write-run-fix
// loop work at all, because the agent can see what its own code produced.
type testResult struct {
	RuntimeError   string            `json:"runtime_error,omitempty"`
	StopForwarding bool              `json:"stop_forwarding"`
	RequestChanged bool              `json:"request_changed"`
	Method         string            `json:"method,omitempty"`
	Path           string            `json:"path,omitempty"`
	RawQuery       string            `json:"raw_query,omitempty"`
	Headers        map[string]string `json:"forwarded_headers,omitempty"`
	Body           string            `json:"forwarded_body,omitempty"`

	ResponseChanged bool   `json:"response_changed"`
	ResponseStatus  int32  `json:"response_status,omitempty"`
	ResponseBody    string `json:"response_body,omitempty"`
}

func invokeFunction(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_test_function",
		Purpose: "Run a function against a made-up request and see exactly what it produces: " +
			"the rewritten body and headers, any response it set, whether it dropped the " +
			"request, and any runtime error. This is how you check a transformation " +
			"before it ever touches live traffic. Feed it a request_body that matches " +
			"the real provider payload — take one from relay_delivery_log or from a " +
			"sample the user gave you rather than inventing one.",
		Params: harness.Object(
			harness.Text("id", "The function ID or name.").Required(),
			harness.Text("request_body", "The request body to feed it, usually JSON.").Required(),
			harness.Text("method", "HTTP method. Defaults to POST."),
			harness.Text("raw_query", "Optional query string, without the leading '?'."),
			harness.Dict("headers", "Optional request headers, as a flat name to value map."),
		),
		Needs: run(harness.DomainFunctions),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				ID          string            `json:"id"`
				RequestBody string            `json:"request_body"`
				Method      string            `json:"method"`
				RawQuery    string            `json:"raw_query"`
				Headers     map[string]string `json:"headers"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.ID == "" {
				return harness.Problem("id is required"), nil
			}
			method := a.Method
			if method == "" {
				method = "POST"
			}
			headers := map[string][]string{}
			for k, v := range a.Headers {
				headers[k] = []string{v}
			}
			// Most providers send JSON, and a function that reads r.headers for
			// the content type would otherwise see nothing and take a branch it
			// would never take in production.
			if _, set := headers["Content-Type"]; !set && json.Valid([]byte(a.RequestBody)) {
				headers["Content-Type"] = []string{"application/json"}
			}

			exec, err := await(ctx, func() (*webhookrelay.ExecuteResponse, error) {
				return api.InvokeFunction(&webhookrelay.InvokeOpts{
					ID: a.ID,
					InvokeFunctionRequest: webhookrelay.InvokeFunctionRequest{
						Headers: headers, RawQuery: a.RawQuery,
						RequestBody: a.RequestBody, Method: method,
					},
				})
			})
			if err != nil {
				return failed("run function "+a.ID, err), nil
			}

			result := testResult{
				RuntimeError:    exec.Error,
				StopForwarding:  exec.StopForwarding,
				RequestChanged:  exec.RequestModified,
				ResponseChanged: exec.ResponseModified,
			}
			if exec.Request != nil {
				result.Method = exec.Request.Method
				result.Path = exec.Request.Path
				result.RawQuery = exec.Request.RawQuery
				result.Body = string(exec.Request.Body)
				result.Headers = flatHeaders(exec.Request.Header)
			}
			if exec.Response != nil {
				result.ResponseStatus = exec.Response.Status
				result.ResponseBody = string(exec.Response.Body)
			}

			out := harness.Data(result)
			if exec.Error != "" {
				// The function failing is the function's problem, not the tool's.
				// Marking it failed is what makes the agent fix the code rather
				// than move on believing it works.
				out.Failed = true
				out.Body = "The function raised an error:\n\n" + out.Body +
					"\n\nFix the source, update the function, and run it again."
				return out.As("function errored: %s", clip(exec.Error, 70)), nil
			}
			return out.As("ran %s", a.ID), nil
		},
	}
}

func deleteFunction(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_delete_function",
		Purpose: "Permanently delete a transformation function. This cannot be undone, and " +
			"any input or output still using it will break — detach it first.",
		Params: harness.Object(
			harness.Text("id", "The function ID or name.").Required(),
		),
		Needs: drop(harness.DomainFunctions),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				ID string `json:"id"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			err = awaitErr(ctx, func() error {
				return api.DeleteFunction(&webhookrelay.FunctionDeleteOptions{ID: a.ID})
			})
			if err != nil {
				return failed("delete function "+a.ID, err), nil
			}
			return harness.Say("Function "+a.ID+" is gone.").As("deleted function %s", a.ID), nil
		},
	}
}

func flatHeaders(h map[string]webhookrelay.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = strings.Join(v.Values, ", ")
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
