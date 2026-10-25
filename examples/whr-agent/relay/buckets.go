package relay

import (
	"context"
	"encoding/json"
	"fmt"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// The SDK's records carry auth credentials, unix timestamps and fully nested
// children. These projections are what reaches the model: they keep secrets out
// of the context window and keep a list of twenty buckets readable.

type bucketShape struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Ephemeral   bool          `json:"ephemeral,omitempty"`
	Suspended   bool          `json:"suspended,omitempty"`
	Auth        string        `json:"auth,omitempty"`
	Inputs      []inputShape  `json:"inputs,omitempty"`
	Outputs     []outputShape `json:"outputs,omitempty"`
	// CloudInputs and CloudOutputs are the queue, topic, storage, email and
	// chat routes. They are listed here because they carry function ids like
	// any other route, and omitting them made a function attached to one look
	// unreferenced — the same failure as leaving out response_function_id.
	CloudInputs  []cloudRouteShape `json:"cloud_inputs,omitempty"`
	CloudOutputs []cloudRouteShape `json:"cloud_outputs,omitempty"`
}

type inputShape struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	EndpointURL string `json:"endpoint_url"`
	FunctionID  string `json:"function_id,omitempty"`
	StatusCode  int    `json:"status_code,omitempty"`
	Description string `json:"description,omitempty"`
}

type outputShape struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Destination string `json:"destination"`
	FunctionID  string `json:"function_id,omitempty"`
	// ResponseFunctionID runs after delivery, on the destination's response.
	// It is a second, independent way an output uses a function, and leaving
	// it out of this projection made a live function look unreferenced: asked
	// which functions nothing used, the agent named one that was attached
	// here, because the only place it appears was invisible.
	ResponseFunctionID string `json:"response_function_id,omitempty"`
	Disabled           bool   `json:"disabled,omitempty"`
	Internal           bool   `json:"internal,omitempty"`
	LockPath           bool   `json:"lock_path,omitempty"`
	Description        string `json:"description,omitempty"`
}

func shapeBucket(b *webhookrelay.Bucket) bucketShape {
	out := bucketShape{
		ID: b.ID, Name: b.Name, Description: b.Description,
		Ephemeral: b.Ephemeral, Suspended: b.Suspended, Auth: authName(b.Auth.Type),
	}
	for _, in := range b.Inputs {
		out.Inputs = append(out.Inputs, shapeInput(in))
	}
	for _, o := range b.Outputs {
		out.Outputs = append(out.Outputs, shapeOutput(o))
	}
	for _, i := range b.ServiceConnectionInputs {
		out.CloudInputs = append(out.CloudInputs, shapeCloudInput(i))
	}
	for _, o := range b.ServiceConnectionOutputs {
		out.CloudOutputs = append(out.CloudOutputs, shapeCloudOutput(o))
	}
	return out
}

func shapeInput(i *webhookrelay.Input) inputShape {
	return inputShape{
		ID: i.ID, Name: i.Name, EndpointURL: i.EndpointURL(), FunctionID: i.FunctionID,
		StatusCode: i.StatusCode, Description: i.Description,
	}
}

func shapeOutput(o *webhookrelay.Output) outputShape {
	return outputShape{
		ID: o.ID, Name: o.Name, Destination: o.Destination, FunctionID: o.FunctionID,
		ResponseFunctionID: o.ResponseFunctionID,
		Disabled:           o.Disabled, Internal: o.Internal, LockPath: o.LockPath,
		Description: o.Description,
	}
}

// authName renders the SDK's auth enum. AuthType marshals to a name in JSON but
// is an integer in Go, so a plain string conversion yields a control character
// rather than a label.
func authName(t webhookrelay.AuthType) string {
	switch t {
	case webhookrelay.AuthTypeNone:
		return "none"
	case webhookrelay.AuthTypeBasic:
		return "basic"
	case webhookrelay.AuthTypeToken:
		return "token"
	default:
		return fmt.Sprintf("unknown(%d)", int(t))
	}
}

func listBuckets(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_buckets",
		Purpose: "List every bucket on the account with everything attached to it: inputs " +
			"(the public endpoints that receive requests), outputs (where those requests " +
			"go), and any cloud routes — queues, topics, storage buckets, inbound email, " +
			"chat webhooks. Start here when you need to know how the account is wired. " +
			"This one call is the whole routing picture, including every function_id and " +
			"response_function_id in use, so there is no need to walk the buckets one by " +
			"one afterwards.",
		Params: harness.NoParams(),
		Needs:  see(harness.DomainRouting),
		Invoke: func(ctx context.Context, _ json.RawMessage) (harness.Output, error) {
			buckets, err := api.WithContext(ctx).ListBuckets(&webhookrelay.BucketListOptions{})
			if err != nil {
				return failed("list buckets", err), nil
			}
			shapes := make([]bucketShape, 0, len(buckets))
			for _, b := range buckets {
				shapes = append(shapes, shapeBucket(b))
			}
			if len(shapes) == 0 {
				return harness.Say("This account has no buckets yet.").As("no buckets"), nil
			}
			return harness.Data(shapes).As("%d buckets", len(shapes)), nil
		},
	}
}

func getBucket(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_bucket",
		Purpose: "Look at one bucket by name or ID, including its inputs, outputs and any " +
			"cloud routes, with the functions attached to each.",
		Params: harness.Object(
			harness.Text("ref", "The bucket name or ID.").Required(),
		),
		Needs: see(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Ref string `json:"ref"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			bucket, err := api.WithContext(ctx).GetBucket(a.Ref)
			if err != nil {
				return failed("get bucket "+a.Ref, err), nil
			}
			return harness.Data(shapeBucket(bucket)).As("bucket %s", bucket.Name), nil
		},
	}
}

func createBucket(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_create_bucket",
		Purpose: "Create a bucket. A default input comes with it — that input's endpoint_url " +
			"is the public URL to give the webhook provider, so report it to the user. " +
			"Add destinations afterwards with relay_create_output.",
		Params: harness.Object(
			harness.Text("name",
				"Short, stable, lowercase-with-hyphens, naming the flow — e.g. 'stripe-to-slack'.").Required(),
			harness.Text("description", "Optional. What this bucket is for."),
		),
		Needs: change(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Name == "" {
				return harness.Problem("name is required"), nil
			}
			bucket, err := api.WithContext(ctx).CreateBucket(&webhookrelay.BucketCreateOptions{
				Name: a.Name, Description: a.Description,
			})
			if err != nil {
				return failed("create bucket "+a.Name, err), nil
			}
			return harness.Data(shapeBucket(bucket)).As("created bucket %s", bucket.Name), nil
		},
	}
}

func updateBucket(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_update_bucket",
		Purpose: "Change a bucket's name, description or ephemeral setting. Fields you omit " +
			"keep their current values.",
		Params: harness.Object(
			harness.Text("ref", "The bucket name or ID.").Required(),
			harness.Text("name", "Optional new name."),
			harness.Text("description", "Optional new description."),
			harness.Flag("ephemeral",
				"Optional. True means the bucket stores no request bodies, query strings or headers."),
		),
		Needs: change(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Ref         string  `json:"ref"`
				Name        *string `json:"name"`
				Description *string `json:"description"`
				Ephemeral   *bool   `json:"ephemeral"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			// Read-then-write: the API replaces the record, so anything not
			// named in the call must be carried over from what is stored.
			current, err := api.WithContext(ctx).GetBucket(a.Ref)
			if err != nil {
				return failed("get bucket "+a.Ref, err), nil
			}
			if a.Name != nil {
				current.Name = *a.Name
			}
			if a.Description != nil {
				current.Description = *a.Description
			}
			if a.Ephemeral != nil {
				current.Ephemeral = *a.Ephemeral
			}
			updated, err := api.WithContext(ctx).UpdateBucket(current)
			if err != nil {
				return failed("update bucket "+a.Ref, err), nil
			}
			return harness.Data(shapeBucket(updated)).As("updated bucket %s", updated.Name), nil
		},
	}
}

func deleteBucket(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_delete_bucket",
		Purpose: "Permanently delete a bucket and everything inside it, including its " +
			"inputs: their endpoint URLs stop accepting webhooks for good. This cannot be " +
			"undone. Only use it for a bucket the user has explicitly asked to remove — " +
			"never to rename or reconfigure one (relay_update_bucket keeps the URLs), and " +
			"never as the first half of \"recreate\" unless the user wants a new URL.",
		Params: harness.Object(
			harness.Text("ref", "The bucket name or ID.").Required(),
			harness.Flag("force", "Delete even if inputs or outputs are still attached."),
		),
		Needs: drop(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Ref   string `json:"ref"`
				Force bool   `json:"force"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			err = api.WithContext(ctx).DeleteBucket(&webhookrelay.BucketDeleteOptions{Ref: a.Ref, Force: a.Force})
			if err != nil {
				return failed("delete bucket "+a.Ref, err), nil
			}
			return harness.Say("Bucket "+a.Ref+" is gone.").As("deleted bucket %s", a.Ref), nil
		},
	}
}
