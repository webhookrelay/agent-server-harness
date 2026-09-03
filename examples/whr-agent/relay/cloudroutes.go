package relay

import (
	"context"
	"encoding/json"
	"fmt"

	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// A cloud route is a bucket input or output backed by a service connection
// rather than an HTTP endpoint: pull from an SQS queue instead of receiving a
// POST, push to an S3 bucket instead of forwarding to a URL.
//
// These stay on the `routing` domain. Creating one is the same authority as
// relay_create_output — it points a bucket somewhere — and it names a
// connection by id without ever touching its credentials. Only the connection
// itself lives on DomainConnections.

type cloudRouteShape struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	ConnectionID string `json:"connection_id,omitempty"`
	FunctionID   string `json:"function_id,omitempty"`
	Status       string `json:"status,omitempty"`
	Error        string `json:"error,omitempty"`
	// Target is the queue, topic, storage bucket or webhook this route reads
	// from or writes to, rendered as one line the model can report verbatim.
	Target string `json:"target,omitempty"`
	// EmailAddress is the inbound address for an email input, which the server
	// computes; it is the thing a user actually needs to be told.
	EmailAddress string `json:"email_address,omitempty"`
}

func shapeCloudInput(i *webhookrelay.ServiceConnectionInput) cloudRouteShape {
	out := cloudRouteShape{
		ID: i.ID, Name: i.Name, Kind: string(i.ServiceConnectionInputType),
		ConnectionID: i.ServiceConnectionID, FunctionID: i.FunctionID,
		Status: string(i.Status), Error: i.Error, EmailAddress: i.EmailAddress,
	}
	switch i.ServiceConnectionInputType {
	case webhookrelay.ServiceConnectionInputTypeGCPPubSub:
		out.Target = i.GCPPubSubInput.SubscriptionName
	case webhookrelay.ServiceConnectionInputTypeAWSSQS:
		out.Target = i.AWSSQSInput.QueueURL
	case webhookrelay.ServiceConnectionInputTypeAWSSNS:
		out.Target = i.AWSSNSInput.TopicARN
	case webhookrelay.ServiceConnectionInputTypeAWSS3:
		out.Target = joinPath(i.AWSS3Input.BucketName, i.AWSS3Input.Prefix)
	case webhookrelay.ServiceConnectionInputTypeGCPGCS:
		out.Target = joinPath(i.GCPGCSInput.BucketName, i.GCPGCSInput.Prefix)
	}
	return out
}

func shapeCloudOutput(o *webhookrelay.ServiceConnectionOutput) cloudRouteShape {
	out := cloudRouteShape{
		ID: o.ID, Name: o.Name, Kind: string(o.ServiceConnectionOutputType),
		ConnectionID: o.ServiceConnectionID, FunctionID: o.FunctionID,
	}
	switch {
	case o.GCPPubSubOutput != nil:
		out.Target = o.GCPPubSubOutput.TopicName
	case o.AWSSQSOutput != nil:
		out.Target = o.AWSSQSOutput.QueueURL
	case o.AWSSNSOutput != nil:
		out.Target = o.AWSSNSOutput.TopicARN
	case o.AWSS3Output != nil:
		out.Target = joinPath(o.AWSS3Output.BucketName, o.AWSS3Output.Prefix)
	case o.GCPGCSOutput != nil:
		out.Target = joinPath(o.GCPGCSOutput.BucketName, o.GCPGCSOutput.Prefix)
	case o.DiscordOutput != nil, o.SlackOutput != nil:
		// The webhook URL is the credential for these two — anyone holding it
		// can post to the channel — so it is named, never quoted.
		out.Target = "an incoming webhook URL held by Webhook Relay"
	}
	return out
}

func joinPath(bucket, prefix string) string {
	if prefix == "" {
		return bucket
	}
	return bucket + "/" + prefix
}

func listCloudRoutes(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_cloud_routes",
		Purpose: "Look at one bucket's cloud routes in detail — the queues, topics, storage " +
			"buckets, inbound email addresses and chat webhooks it is wired to, with each " +
			"one's live status and last error. Use this to diagnose a single route that " +
			"is failing. You do not need it to find out which routes exist or which " +
			"functions they use: relay_buckets and relay_bucket already include every " +
			"cloud route with its function_id. Calling this per bucket across an account " +
			"is a mistake — it is one request each, for data you already have.",
		Params: harness.Object(
			harness.Text("bucket", "The bucket name or ID.").Required(),
		),
		Needs: see(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Bucket string `json:"bucket"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Bucket == "" {
				return harness.Problem("bucket is required — call relay_buckets to find it"), nil
			}
			inputs, err := api.WithContext(ctx).ListServiceConnectionInputs(a.Bucket)
			if err != nil {
				return failed("list cloud inputs for "+a.Bucket, err), nil
			}
			outputs, err := api.WithContext(ctx).ListServiceConnectionOutputs(a.Bucket)
			if err != nil {
				return failed("list cloud outputs for "+a.Bucket, err), nil
			}
			if len(inputs) == 0 && len(outputs) == 0 {
				return harness.Say("Bucket " + a.Bucket + " has no cloud routes — it uses only " +
					"HTTP inputs and outputs.").As("no cloud routes"), nil
			}
			in := make([]cloudRouteShape, 0, len(inputs))
			for _, i := range inputs {
				in = append(in, shapeCloudInput(i))
			}
			out := make([]cloudRouteShape, 0, len(outputs))
			for _, o := range outputs {
				out = append(out, shapeCloudOutput(o))
			}
			return harness.Data(map[string]any{"cloud_inputs": in, "cloud_outputs": out}).
				As("%d cloud inputs, %d cloud outputs", len(in), len(out)), nil
		},
	}
}

func createCloudInput(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_create_cloud_input",
		Purpose: "Give a bucket a cloud source: pull messages from an SQS queue, an SNS " +
			"topic or a Pub/Sub subscription, react to new objects in S3 or GCS, or " +
			"accept inbound email. Everything it receives then flows through the " +
			"bucket's outputs exactly as an HTTP request would. Every kind except " +
			"'email' needs a connection_id from relay_connections. For 'email' the " +
			"server computes an inbound address — report it to the user, it is the " +
			"whole point.",
		Params: harness.Object(
			harness.Text("bucket", "The bucket name or ID.").Required(),
			harness.Text("name", "Short name for this source, e.g. 'orders-queue'.").Required(),
			harness.Choice("kind", "Where it reads from.",
				"aws_sqs", "aws_sns", "gcp_pubsub", "aws_s3", "gcp_gcs", "email").Required(),
			harness.Text("connection_id",
				"The cloud connection to use, from relay_connections. Required for every kind except email."),
			harness.Text("queue_url", "aws_sqs: the queue URL or ARN."),
			harness.Text("topic_arn", "aws_sns: the topic ARN."),
			harness.Text("subscription_name", "gcp_pubsub: the subscription name."),
			harness.Text("storage_bucket", "aws_s3 / gcp_gcs: the storage bucket name."),
			harness.Text("prefix", "aws_s3 / gcp_gcs: optional key prefix to watch."),
			harness.Text("region", "aws_*: optional region; derived from the URL or ARN when omitted."),
			harness.Choice("file_format", "aws_s3 / gcp_gcs: how each object is read.",
				"json", "body_only", "har"),
			harness.Text("function_id", "Optional function ID that transforms each message on the way in."),
		),
		Needs: change(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Bucket           string `json:"bucket"`
				Name             string `json:"name"`
				Kind             string `json:"kind"`
				ConnectionID     string `json:"connection_id"`
				QueueURL         string `json:"queue_url"`
				TopicARN         string `json:"topic_arn"`
				SubscriptionName string `json:"subscription_name"`
				StorageBucket    string `json:"storage_bucket"`
				Prefix           string `json:"prefix"`
				Region           string `json:"region"`
				FileFormat       string `json:"file_format"`
				FunctionID       string `json:"function_id"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Bucket == "" || a.Name == "" || a.Kind == "" {
				return harness.Problem("bucket, name and kind are all required"), nil
			}
			kind := webhookrelay.ServiceConnectionInputType(a.Kind)
			if kind != webhookrelay.ServiceConnectionInputTypeEmail && a.ConnectionID == "" {
				return harness.Problem(
					"connection_id is required for %s — call relay_connections to find one, "+
						"or create one with relay_save_connection", a.Kind), nil
			}
			bucket, err := api.WithContext(ctx).GetBucket(a.Bucket)
			if err != nil {
				return failed("get bucket "+a.Bucket, err), nil
			}

			input := &webhookrelay.ServiceConnectionInput{
				Name: a.Name, BucketID: bucket.ID, FunctionID: a.FunctionID,
				ServiceConnectionID: a.ConnectionID, ServiceConnectionInputType: kind,
			}
			format := webhookrelay.ObjectStorageFileFormat(a.FileFormat)
			switch kind {
			case webhookrelay.ServiceConnectionInputTypeAWSSQS:
				input.AWSSQSInput = webhookrelay.AWSSQSInput{QueueURL: a.QueueURL, Region: a.Region}
			case webhookrelay.ServiceConnectionInputTypeAWSSNS:
				input.AWSSNSInput = webhookrelay.AWSSNSInput{TopicARN: a.TopicARN, Region: a.Region}
			case webhookrelay.ServiceConnectionInputTypeGCPPubSub:
				input.GCPPubSubInput = webhookrelay.GCPPubSubInput{SubscriptionName: a.SubscriptionName}
			case webhookrelay.ServiceConnectionInputTypeAWSS3:
				input.AWSS3Input = webhookrelay.AWSS3Input{
					BucketName: a.StorageBucket, Region: a.Region, Prefix: a.Prefix, FileFormat: format}
			case webhookrelay.ServiceConnectionInputTypeGCPGCS:
				input.GCPGCSInput = webhookrelay.GCPGCSInput{
					BucketName: a.StorageBucket, Prefix: a.Prefix, FileFormat: format}
			case webhookrelay.ServiceConnectionInputTypeEmail:
				input.EmailInput = webhookrelay.EmailInput{Enabled: true}
			default:
				return harness.Problem("kind %q is not a cloud source this tool can create", a.Kind), nil
			}

			created, err := api.WithContext(ctx).CreateServiceConnectionInput(input)
			if err != nil {
				return failed("create cloud input "+a.Name, err), nil
			}
			out := harness.Data(shapeCloudInput(created))
			if created.EmailAddress != "" {
				out = out.Plus("Mail sent to %s now flows through this bucket. Give the user "+
					"that address.", created.EmailAddress)
			}
			return out.As("created cloud input %s", created.Name), nil
		},
	}
}

func createCloudOutput(api *webhookrelay.API) harness.Tool {
	return harness.Tool{
		Name: "relay_create_cloud_output",
		Purpose: "Give a bucket a cloud destination: publish to an SQS queue, an SNS topic " +
			"or a Pub/Sub topic, archive every request to S3 or GCS, or post to Slack or " +
			"Discord. Everything the bucket receives is delivered there, alongside any " +
			"HTTP outputs. The cloud kinds need a connection_id from relay_connections; " +
			"slack and discord take an incoming webhook URL from the user instead.",
		Params: harness.Object(
			harness.Text("bucket", "The bucket name or ID.").Required(),
			harness.Text("name", "Short name for this destination, e.g. 'archive'.").Required(),
			harness.Choice("kind", "Where it delivers to.",
				"aws_sqs", "aws_sns", "gcp_pubsub", "aws_s3", "gcp_gcs", "slack", "discord").Required(),
			harness.Text("connection_id",
				"The cloud connection to use, from relay_connections. Required for the aws_* and gcp_* kinds."),
			harness.Text("queue_url", "aws_sqs: the queue URL or ARN."),
			harness.Text("topic_arn", "aws_sns: the topic ARN."),
			harness.Text("topic_name", "gcp_pubsub: the topic name."),
			harness.Text("storage_bucket", "aws_s3 / gcp_gcs: the storage bucket name."),
			harness.Text("prefix", "aws_s3 / gcp_gcs: optional key prefix to write under."),
			harness.Text("region", "aws_*: optional region; derived from the URL or ARN when omitted."),
			harness.Choice("file_format", "aws_s3 / gcp_gcs: how each request is stored.",
				"json", "body_only", "har"),
			harness.Text("webhook_url", "slack / discord: the incoming webhook URL, from the user."),
			harness.Text("function_id",
				"Optional function ID that transforms each request just before this destination sees it."),
		),
		Needs: change(harness.DomainRouting),
		Invoke: func(ctx context.Context, args json.RawMessage) (harness.Output, error) {
			a, err := harness.Decode[struct {
				Bucket        string `json:"bucket"`
				Name          string `json:"name"`
				Kind          string `json:"kind"`
				ConnectionID  string `json:"connection_id"`
				QueueURL      string `json:"queue_url"`
				TopicARN      string `json:"topic_arn"`
				TopicName     string `json:"topic_name"`
				StorageBucket string `json:"storage_bucket"`
				Prefix        string `json:"prefix"`
				Region        string `json:"region"`
				FileFormat    string `json:"file_format"`
				WebhookURL    string `json:"webhook_url"`
				FunctionID    string `json:"function_id"`
			}](args)
			if err != nil {
				return harness.Problem("%v", err), nil
			}
			if a.Bucket == "" || a.Name == "" || a.Kind == "" {
				return harness.Problem("bucket, name and kind are all required"), nil
			}
			kind := webhookrelay.ServiceConnectionOutputType(a.Kind)
			chat := kind == webhookrelay.ServiceConnectionOutputTypeSlack ||
				kind == webhookrelay.ServiceConnectionOutputTypeDiscord
			if !chat && a.ConnectionID == "" {
				return harness.Problem(
					"connection_id is required for %s — call relay_connections to find one, "+
						"or create one with relay_save_connection", a.Kind), nil
			}
			if chat && a.WebhookURL == "" {
				return harness.Problem("webhook_url is required for %s; ask the user for it", a.Kind), nil
			}
			bucket, err := api.WithContext(ctx).GetBucket(a.Bucket)
			if err != nil {
				return failed("get bucket "+a.Bucket, err), nil
			}

			output := &webhookrelay.ServiceConnectionOutput{
				Name: a.Name, BucketID: bucket.ID, FunctionID: a.FunctionID,
				ServiceConnectionID: a.ConnectionID, ServiceConnectionOutputType: kind,
			}
			format := webhookrelay.ObjectStorageFileFormat(a.FileFormat)
			switch kind {
			case webhookrelay.ServiceConnectionOutputTypeAWSSQS:
				output.AWSSQSOutput = &webhookrelay.AWSSQSOutput{QueueURL: a.QueueURL, Region: a.Region}
			case webhookrelay.ServiceConnectionOutputTypeAWSSNS:
				output.AWSSNSOutput = &webhookrelay.AWSSNSOutput{TopicARN: a.TopicARN, Region: a.Region}
			case webhookrelay.ServiceConnectionOutputTypeGCPPubSub:
				output.GCPPubSubOutput = &webhookrelay.GCPPubSubOutput{TopicName: a.TopicName}
			case webhookrelay.ServiceConnectionOutputTypeAWSS3:
				output.AWSS3Output = &webhookrelay.AWSS3Output{
					BucketName: a.StorageBucket, Region: a.Region, Prefix: a.Prefix, FileFormat: format}
			case webhookrelay.ServiceConnectionOutputTypeGCPGCS:
				output.GCPGCSOutput = &webhookrelay.GCPGCSOutput{
					BucketName: a.StorageBucket, Prefix: a.Prefix, FileFormat: format}
			case webhookrelay.ServiceConnectionOutputTypeSlack:
				output.SlackOutput = &webhookrelay.SlackOutput{WebhookURL: a.WebhookURL}
			case webhookrelay.ServiceConnectionOutputTypeDiscord:
				output.DiscordOutput = &webhookrelay.DiscordOutput{WebhookURL: a.WebhookURL}
			default:
				return harness.Problem("kind %q is not a cloud destination this tool can create", a.Kind), nil
			}

			created, err := api.WithContext(ctx).CreateServiceConnectionOutput(output)
			if err != nil {
				return failed("create cloud output "+a.Name, err), nil
			}
			return harness.Data(shapeCloudOutput(created)).
				As("created cloud output %s", created.Name), nil
		},
	}
}

func deleteCloudRoute(api *webhookrelay.API, kind string) harness.Tool {
	name, verb := "relay_delete_cloud_input", "source"
	if kind == "output" {
		name, verb = "relay_delete_cloud_output", "destination"
	}
	return harness.Tool{
		Name: name,
		Purpose: fmt.Sprintf("Permanently remove a cloud %s from a bucket. This cannot be "+
			"undone. The cloud connection it used is left alone — this removes only the "+
			"wiring, not the credentials.", verb),
		Params: harness.Object(
			harness.Text("bucket", "The bucket name or ID.").Required(),
			harness.Text("id", "The cloud "+kind+" ID, from relay_cloud_routes.").Required(),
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
			if a.Bucket == "" || a.ID == "" {
				return harness.Problem("bucket and id are both required"), nil
			}
			if kind == "output" {
				err = api.WithContext(ctx).DeleteServiceConnectionOutput(a.Bucket, a.ID)
			} else {
				err = api.WithContext(ctx).DeleteServiceConnectionInput(a.Bucket, a.ID)
			}
			if err != nil {
				return failed("delete cloud "+kind+" "+a.ID, err), nil
			}
			return harness.Say("Cloud "+kind+" "+a.ID+" removed from "+a.Bucket+".").
				As("deleted cloud %s %s", kind, a.ID), nil
		},
	}
}
