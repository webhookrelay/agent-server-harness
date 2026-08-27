// A complete, annotated tool. Copy the shape, not the domain.
//
// This one is deliberately awkward: it takes optional updates, so it has to do
// a read-then-write, and it returns customer-visible data, so it has to
// project. Most tools are simpler than this.
package example

import (
	"context"
	"encoding/json"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// The projection. Never hand the SDK type to the model: webhookrelay.Bucket
// embeds BucketAuth, which carries Password and Token.
type bucketShape struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Ephemeral   bool   `json:"ephemeral,omitempty"`
	Auth        string `json:"auth,omitempty"` // the label, never the secret
}

func shape(b *webhookrelay.Bucket) bucketShape {
	return bucketShape{
		ID: b.ID, Name: b.Name, Description: b.Description,
		Ephemeral: b.Ephemeral, Auth: authName(b.Auth.Type),
	}
}

// The tool is a constructor closing over an already-authenticated,
// tenant-scoped client. The agent cannot name an account because account
// identity is in this closure and never in Params.
func updateBucket(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_update_bucket",

		// Purpose is how the model chooses. Say when to use it, what comes
		// back, and anything it must not assume.
		Purpose: "Change a bucket's name, description or ephemeral setting. " +
			"Fields you omit keep their current values.",

		Params: harness.Object(
			harness.Text("ref", "The bucket name or ID.").Required(),
			harness.Text("name", "Optional new name."),
			harness.Text("description", "Optional new description."),
			harness.Flag("ephemeral",
				"Optional. True means the bucket stores no request bodies, query strings or headers."),
		),

		// One scope. Narrowest access that does the job.
		Needs: harness.Need(harness.DomainRouting, harness.Change),

		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			// Pointer fields distinguish "not supplied" from "set to empty".
			// With plain strings, omitting description would silently clear it.
			a, err := harness.Decode[struct {
				Ref         string  `json:"ref"`
				Name        *string `json:"name"`
				Description *string `json:"description"`
				Ephemeral   *bool   `json:"ephemeral"`
			}](args)
			if err != nil {
				// A malformed argument is the model's mistake to recover from.
				return harness.Problem("%v", err), nil
			}

			// Read-then-write: the API replaces the record, so anything not
			// named in the call must come from what is stored.
			//
			// await() bridges the SDK's context-free methods so a cancelled
			// turn returns promptly. See TODO(sdk-context) in relay/client.go.
			current, err := await(ctx, func() (*webhookrelay.Bucket, error) {
				return api.GetBucket(a.Ref)
			})
			if err != nil {
				// Say what to do next, not just what went wrong.
				return harness.Problem(
					"Could not get bucket %s: %v. List buckets and check the "+
						"name or ID exists.", a.Ref, err), nil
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

			updated, err := await(ctx, func() (*webhookrelay.Bucket, error) {
				return api.UpdateBucket(current)
			})
			if err != nil {
				return harness.Problem("Could not update bucket %s: %v", a.Ref, err), nil
			}

			// Data() for the model, As() for the human watching the stream.
			// The error return stays nil: the call succeeded.
			return harness.Data(shape(updated)).As("updated bucket %s", updated.Name), nil
		},
	}
}
