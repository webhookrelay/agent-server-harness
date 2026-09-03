package relay

import (
	"context"
	"encoding/json"
	"fmt"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

func listInputs(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_inputs",
		Purpose: "List inputs — the public endpoints that receive requests. Omit bucket to " +
			"see every input on the account.",
		Params: harness.Object(
			harness.Text("bucket", "Optional bucket name or ID to narrow the list."),
		),
		Needs: see(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Bucket string `json:"bucket"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			inputs, err := api.WithContext(ctx).ListInputs(&webhookrelay.InputListOptions{Bucket: a.Bucket})
			if err != nil {
				return failed("list inputs", err), nil
			}
			shapes := make([]inputShape, 0, len(inputs))
			for _, in := range inputs {
				shapes = append(shapes, shapeInput(in))
			}
			return harness.Data(shapes).As("%d inputs", len(shapes)), nil
		},
	}
}

func updateInput(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_update_input",
		Purpose: "Change an input: attach or detach a transformation function, set the " +
			"response the provider receives, or rename it. A function on an input runs " +
			"on the way in and can shape the reply to the provider. To transform only " +
			"what one destination receives, put the function on that output instead.",
		Params: harness.Object(
			harness.Text("id", "The input ID.").Required(),
			harness.Text("name", "Optional new name."),
			harness.Text("function_id",
				"Optional function ID to attach. Pass an empty string to detach."),
			harness.Number("status_code", "Optional status code returned to the caller."),
			harness.Text("body", "Optional response body returned to the caller."),
			harness.Text("description", "Optional new description."),
			harness.Text("path_prefix", "Optional custom path prefix on the endpoint."),
		),
		Needs: change(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				ID          string  `json:"id"`
				Name        *string `json:"name"`
				FunctionID  *string `json:"function_id"`
				StatusCode  *int    `json:"status_code"`
				Body        *string `json:"body"`
				Description *string `json:"description"`
				PathPrefix  *string `json:"path_prefix"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.ID == "" {
				return harness.Problem("id is required — call relay_inputs to find it"), nil
			}
			current, err := findInput(ctx, api, a.ID)
			if err != nil {
				return failed("find input "+a.ID, err), nil
			}
			if a.Name != nil {
				current.Name = *a.Name
			}
			if a.FunctionID != nil {
				current.FunctionID = *a.FunctionID
			}
			if a.StatusCode != nil {
				current.StatusCode = *a.StatusCode
			}
			if a.Body != nil {
				current.Body = *a.Body
			}
			if a.Description != nil {
				current.Description = *a.Description
			}
			if a.PathPrefix != nil {
				current.PathPrefix = *a.PathPrefix
			}
			updated, err := api.WithContext(ctx).UpdateInput(current)
			if err != nil {
				return failed("update input "+a.ID, err), nil
			}
			return harness.Data(shapeInput(updated)).As("updated input %s", updated.Name), nil
		},
	}
}

// findInput locates an input across the account. The SDK lists inputs per
// bucket, so this is the lookup the update path needs when the model holds only
// an ID.
func findInput(ctx context.Context, api *webhookrelay.API, ref string) (*webhookrelay.Input, error) {
	inputs, err := api.WithContext(ctx).ListInputs(&webhookrelay.InputListOptions{})
	if err != nil {
		return nil, err
	}
	for _, in := range inputs {
		if in.ID == ref || in.Name == ref {
			return in, nil
		}
	}
	return nil, fmt.Errorf("no input with id or name %q", ref)
}

func listOutputs(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_outputs",
		Purpose: "List outputs — the destinations requests are forwarded to. Omit bucket to " +
			"see every output on the account.",
		Params: harness.Object(
			harness.Text("bucket", "Optional bucket name or ID to narrow the list."),
		),
		Needs: see(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Bucket string `json:"bucket"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			outputs, err := api.WithContext(ctx).ListOutputs(&webhookrelay.OutputListOptions{Bucket: a.Bucket})
			if err != nil {
				return failed("list outputs", err), nil
			}
			shapes := make([]outputShape, 0, len(outputs))
			for _, o := range outputs {
				shapes = append(shapes, shapeOutput(o))
			}
			return harness.Data(shapes).As("%d outputs", len(shapes)), nil
		},
	}
}

func createOutput(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_create_output",
		Purpose: "Add a destination to a bucket. Everything the bucket receives is forwarded " +
			"to it; add several to fan out. Set internal to true when the destination is " +
			"on localhost or a private network, which requires a running relay agent at " +
			"the other end. To attach a function, function_id must be its ID, never its " +
			"name; reuse the ID returned by relay_create_function or read it with " +
			"relay_function.",
		Params: harness.Object(
			harness.Text("bucket", "The bucket name or ID.").Required(),
			harness.Text("name", "Short name for this destination, e.g. 'slack'.").Required(),
			harness.Text("destination", "The full destination URL.").Required(),
			harness.Text("function_id",
				"Optional function ID—not its name—that transforms requests just before this destination sees them. Use the ID returned by relay_create_function or relay_function."),
			harness.Text("response_function_id",
				"Optional function ID that runs AFTER delivery, once the destination's response or the final error is known. Use it to alert on failures or push metrics, not to reshape the request."),
			harness.Flag("internal", "True when the destination is on localhost or a private network."),
			harness.Flag("lock_path", "True prevents the request path from extending the destination URL."),
			harness.Number("timeout", "Optional destination response timeout, in seconds."),
			harness.Text("description", "Optional description."),
		),
		Needs: change(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Bucket             string `json:"bucket"`
				Name               string `json:"name"`
				Destination        string `json:"destination"`
				FunctionID         string `json:"function_id"`
				ResponseFunctionID string `json:"response_function_id"`
				Internal           bool   `json:"internal"`
				LockPath           bool   `json:"lock_path"`
				Timeout            int    `json:"timeout"`
				Description        string `json:"description"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Bucket == "" || a.Name == "" || a.Destination == "" {
				return harness.Problem("bucket, name and destination are all required"), nil
			}
			bucket, err := api.WithContext(ctx).GetBucket(a.Bucket)
			if err != nil {
				return failed("get bucket "+a.Bucket, err), nil
			}
			created, err := api.WithContext(ctx).CreateOutput(&webhookrelay.Output{
				BucketID: bucket.ID, Name: a.Name, Destination: a.Destination,
				FunctionID: a.FunctionID, ResponseFunctionID: a.ResponseFunctionID,
				Internal: a.Internal, LockPath: a.LockPath,
				Timeout: a.Timeout, Description: a.Description,
			})
			if err != nil {
				return failed("create output "+a.Name, err), nil
			}
			return harness.Data(shapeOutput(created)).
				As("created output %s to %s", created.Name, created.Destination), nil
		},
	}
}

func updateOutput(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_update_output",
		Purpose: "Change a destination: point it somewhere else, attach or detach a " +
			"transformation function, or disable it without removing it.",
		Params: harness.Object(
			harness.Text("bucket", "The bucket the output belongs to.").Required(),
			harness.Text("id", "The output ID or name.").Required(),
			harness.Text("name", "Optional new name."),
			harness.Text("destination", "Optional new destination URL."),
			harness.Text("function_id",
				"Optional function ID to attach. Pass an empty string to detach."),
			harness.Text("response_function_id",
				"Optional function ID that runs after delivery, on the destination's response. Pass an empty string to detach."),
			harness.Flag("disabled", "Optional. True stops forwarding here without deleting it."),
			harness.Flag("lock_path", "Optional lock-path setting."),
			harness.Number("timeout", "Optional response timeout, in seconds."),
			harness.Text("description", "Optional new description."),
		),
		Needs: change(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Bucket             string  `json:"bucket"`
				ID                 string  `json:"id"`
				Name               *string `json:"name"`
				Destination        *string `json:"destination"`
				FunctionID         *string `json:"function_id"`
				ResponseFunctionID *string `json:"response_function_id"`
				Disabled           *bool   `json:"disabled"`
				LockPath           *bool   `json:"lock_path"`
				Timeout            *int    `json:"timeout"`
				Description        *string `json:"description"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			current, err := findOutput(ctx, api, a.Bucket, a.ID)
			if err != nil {
				return failed("find output "+a.ID, err), nil
			}
			if a.Name != nil {
				current.Name = *a.Name
			}
			if a.Destination != nil {
				current.Destination = *a.Destination
			}
			if a.FunctionID != nil {
				current.FunctionID = *a.FunctionID
			}
			if a.ResponseFunctionID != nil {
				current.ResponseFunctionID = *a.ResponseFunctionID
			}
			if a.Disabled != nil {
				current.Disabled = *a.Disabled
			}
			if a.LockPath != nil {
				current.LockPath = *a.LockPath
			}
			if a.Timeout != nil {
				current.Timeout = *a.Timeout
			}
			if a.Description != nil {
				current.Description = *a.Description
			}
			updated, err := api.WithContext(ctx).UpdateOutput(current)
			if err != nil {
				return failed("update output "+a.ID, err), nil
			}
			return harness.Data(shapeOutput(updated)).As("updated output %s", updated.Name), nil
		},
	}
}

func findOutput(ctx context.Context, api *webhookrelay.API, bucket, ref string) (*webhookrelay.Output, error) {
	if ref == "" {
		return nil, fmt.Errorf("output id is required")
	}
	outputs, err := api.WithContext(ctx).ListOutputs(&webhookrelay.OutputListOptions{Bucket: bucket})
	if err != nil {
		return nil, err
	}
	for _, o := range outputs {
		if o.ID == ref || o.Name == ref {
			return o, nil
		}
	}
	return nil, fmt.Errorf("no output with id or name %q in bucket %q", ref, bucket)
}

func deleteOutput(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name:    "relay_delete_output",
		Purpose: "Permanently remove a destination from a bucket. This cannot be undone.",
		Params: harness.Object(
			harness.Text("bucket", "The bucket name or ID.").Required(),
			harness.Text("id", "The output ID or name.").Required(),
		),
		Needs: drop(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Bucket string `json:"bucket"`
				ID     string `json:"id"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			err = api.WithContext(ctx).DeleteOutput(&webhookrelay.OutputDeleteOptions{
				Bucket: a.Bucket, Output: a.ID,
			})
			if err != nil {
				return failed("delete output "+a.ID, err), nil
			}
			return harness.Say(fmt.Sprintf("Output %s removed from %s.", a.ID, a.Bucket)).
				As("deleted output %s", a.ID), nil
		},
	}
}
