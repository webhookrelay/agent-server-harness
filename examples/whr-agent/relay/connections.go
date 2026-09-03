package relay

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// DomainConnections is the permission domain for stored cloud-provider
// credentials — the AWS, GCP and Azure connections a bucket's cloud inputs and
// outputs are built on.
//
// It is deliberately not `routing`. A routing change moves webhooks around
// inside the account; a connection holds a credential that reaches into the
// customer's own cloud, and standing access to their S3 or Pub/Sub is a
// different kind of authority from adding an HTTP destination. Separating them
// means a host can let an agent wire up buckets all day without ever being
// able to write a cloud credential.
//
// Domain is an open string, so declaring one here needs no change to the core
// — the same way tools/fs brings `files` and tools/codemode brings `code`.
const DomainConnections harness.Domain = "connections"

// The cloud inputs and outputs themselves stay on `routing`. A service
// connection input IS an input on a bucket: it is the same authority as
// relay_create_output, pointed at a queue instead of a URL, and it references
// a connection by id without ever seeing its credentials.

type connectionShape struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Provider    string `json:"provider"`
	Status      string `json:"status,omitempty"`
	Error       string `json:"error,omitempty"`
	LastChecked string `json:"last_checked,omitempty"`
	// Identity names the non-secret half of the credential — the access key id,
	// the service account email — so the agent can tell two connections apart
	// and report which one it used. The secret half never appears: the API
	// redacts it, and this projection has nowhere to put it if it did not.
	Identity string `json:"identity,omitempty"`
	Project  string `json:"project,omitempty"`
}

func shapeConnection(c *webhookrelay.ServiceConnection) connectionShape {
	out := connectionShape{
		ID: c.ID, Name: c.Name, Provider: string(c.ServiceType),
		Status: string(c.Status), Error: c.Error,
	}
	if !c.LastChecked.IsZero() {
		out.LastChecked = c.LastChecked.UTC().Format(time.RFC3339)
	}
	switch c.ServiceType {
	case webhookrelay.ServiceAWS:
		out.Identity = c.AWSServiceConnection.AccessKeyID
	case webhookrelay.ServiceGCP:
		out.Identity = c.GCPServiceConnection.ServiceAccountEmail
		out.Project = c.GCPServiceConnection.ProjectID
	case webhookrelay.ServiceAzure:
		out.Identity = c.AzureServiceConnection.ClientID
		out.Project = c.AzureServiceConnection.TenantID
	}
	return out
}

func listConnections(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_connections",
		Purpose: "List the stored cloud connections — the AWS, GCP and Azure credentials " +
			"that cloud inputs and outputs are built on — with each one's health status. " +
			"Start here before wiring a bucket to a queue, a topic or a storage bucket: " +
			"you need a connection's id to attach anything to it. Secrets are never " +
			"returned. A connection whose status is 'error' explains why in its error " +
			"field, and every route built on it is failing too.",
		Params: harness.NoParams(),
		Needs:  see(DomainConnections),
		Invoke: func(ctx context.Context, _ json.RawMessage) (harness.Output, error) {
			conns, err := api.WithContext(ctx).ListServiceConnections(
				&webhookrelay.ServiceConnectionListOptions{})
			if err != nil {
				return failed("list cloud connections", err), nil
			}
			if len(conns) == 0 {
				return harness.Say("This account has no cloud connections. Create one with " +
					"relay_save_connection before wiring a bucket to a cloud service.").
					As("no connections"), nil
			}
			shapes := make([]connectionShape, 0, len(conns))
			for _, c := range conns {
				shapes = append(shapes, shapeConnection(c))
			}
			return harness.Data(shapes).As("%d connections", len(shapes)), nil
		},
	}
}

func saveConnection(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_save_connection",
		Purpose: "Store or update a cloud connection: the credentials Webhook Relay uses to " +
			"reach the user's AWS, GCP or Azure account. Pass id to update an existing " +
			"one, or omit it to create. Only ever use credentials the user gave you in " +
			"this conversation — never invent one, never copy one out of a delivery log " +
			"or a function's source, and never repeat one back in your reply. On update, " +
			"leaving the secret empty keeps the stored one, which is how you rename a " +
			"connection without being given the secret again.",
		Params: harness.Object(
			harness.Text("id", "The connection ID. Omit to create a new one."),
			harness.Text("name", "Short name, e.g. 'prod-aws'. Required when creating."),
			harness.Choice("provider", "Which cloud. Required when creating.", "aws", "gcp", "azure"),
			harness.Text("access_key_id", "AWS only: the access key ID."),
			harness.Text("secret_access_key", "AWS only: the secret access key, from the user."),
			harness.Text("project_id", "GCP only: the project ID."),
			harness.Text("service_account_email", "GCP only: the service account email."),
			harness.Text("service_account_key", "GCP only: the service account key JSON, from the user."),
			harness.Text("tenant_id", "Azure only: the tenant ID."),
			harness.Text("client_id", "Azure only: the client ID."),
			harness.Text("client_secret", "Azure only: the client secret, from the user."),
		),
		Needs: change(DomainConnections),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				ID                  string `json:"id"`
				Name                string `json:"name"`
				Provider            string `json:"provider"`
				AccessKeyID         string `json:"access_key_id"`
				SecretAccessKey     string `json:"secret_access_key"`
				ProjectID           string `json:"project_id"`
				ServiceAccountEmail string `json:"service_account_email"`
				ServiceAccountKey   string `json:"service_account_key"`
				TenantID            string `json:"tenant_id"`
				ClientID            string `json:"client_id"`
				ClientSecret        string `json:"client_secret"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}

			conn := &webhookrelay.ServiceConnection{ID: a.ID, Name: a.Name}
			if a.ID != "" {
				// Read-then-write: the API replaces the record, so a field the
				// call does not name has to be carried over from what is stored.
				current, err := api.WithContext(ctx).GetServiceConnection(a.ID)
				if err != nil {
					return failed("get connection "+a.ID, err), nil
				}
				conn = current
				if a.Name != "" {
					conn.Name = a.Name
				}
			} else {
				if a.Name == "" || a.Provider == "" {
					return harness.Problem("name and provider are both required to create a connection"), nil
				}
			}
			if a.Provider != "" {
				conn.ServiceType = webhookrelay.ServiceType(a.Provider)
			}

			// An empty secret means "keep the stored one": the API redacts
			// secrets on read, so writing back what was read would replace a
			// live credential with the literal string "****".
			switch conn.ServiceType {
			case webhookrelay.ServiceAWS:
				setIf(&conn.AWSServiceConnection.AccessKeyID, a.AccessKeyID)
				setIf(&conn.AWSServiceConnection.SecretAccessKey, a.SecretAccessKey)
				conn.AWSServiceConnection.SecretAccessKey = unredact(conn.AWSServiceConnection.SecretAccessKey)
			case webhookrelay.ServiceGCP:
				setIf(&conn.GCPServiceConnection.ProjectID, a.ProjectID)
				setIf(&conn.GCPServiceConnection.ServiceAccountEmail, a.ServiceAccountEmail)
				setIf(&conn.GCPServiceConnection.ServiceAccountKey, a.ServiceAccountKey)
				conn.GCPServiceConnection.ServiceAccountKey = unredact(conn.GCPServiceConnection.ServiceAccountKey)
			case webhookrelay.ServiceAzure:
				setIf(&conn.AzureServiceConnection.TenantID, a.TenantID)
				setIf(&conn.AzureServiceConnection.ClientID, a.ClientID)
				setIf(&conn.AzureServiceConnection.ClientSecret, a.ClientSecret)
				conn.AzureServiceConnection.ClientSecret = unredact(conn.AzureServiceConnection.ClientSecret)
			default:
				return harness.Problem(
					"provider must be aws, gcp or azure, not %q", conn.ServiceType), nil
			}

			var saved *webhookrelay.ServiceConnection
			if a.ID == "" {
				saved, err = api.WithContext(ctx).CreateServiceConnection(conn)
			} else {
				saved, err = api.WithContext(ctx).UpdateServiceConnection(conn)
			}
			if err != nil {
				return failed("save connection "+conn.Name, err), nil
			}
			return harness.Data(shapeConnection(saved)).
				Plus("Attach a bucket to it with relay_create_cloud_input or "+
					"relay_create_cloud_output, using id %q.", saved.ID).
				As("saved connection %s", saved.Name), nil
		},
	}
}

// redactedSecret is what the API returns in place of a stored secret. Writing
// it back on update would overwrite a live credential with four asterisks.
const redactedSecret = "****"

func unredact(value string) string {
	if strings.Trim(value, "*") == "" {
		return ""
	}
	return value
}

func setIf(target *string, value string) {
	if value != "" {
		*target = value
	}
}

func deleteConnection(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_delete_connection",
		Purpose: "Permanently delete a stored cloud connection. Every cloud input and " +
			"output built on it stops working immediately — list them with " +
			"relay_cloud_routes first and tell the user what will break.",
		Params: harness.Object(
			harness.Text("id", "The connection ID.").Required(),
		),
		Needs: drop(DomainConnections),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				ID string `json:"id"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.ID == "" {
				return harness.Problem("id is required — call relay_connections to find it"), nil
			}
			if err := api.WithContext(ctx).DeleteServiceConnection(a.ID); err != nil {
				return failed("delete connection "+a.ID, err), nil
			}
			return harness.Say("Connection "+a.ID+" is gone.").As("deleted connection %s", a.ID), nil
		},
	}
}
