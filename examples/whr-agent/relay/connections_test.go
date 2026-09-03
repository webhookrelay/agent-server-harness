package relay

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// A connection holds standing access to the customer's own cloud. The secret
// half must never reach the model, the summary, or anything a host logs from
// either — the API redacts it, and this projection has nowhere to put it if it
// ever stopped.
func TestConnectionProjectionCarriesNoSecret(t *testing.T) {
	for _, c := range []*webhookrelay.ServiceConnection{
		{ID: "scn_1", Name: "prod-aws", ServiceType: webhookrelay.ServiceAWS,
			AWSServiceConnection: webhookrelay.AWSServiceConnection{
				AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "super-secret"}},
		{ID: "scn_2", Name: "prod-gcp", ServiceType: webhookrelay.ServiceGCP,
			GCPServiceConnection: webhookrelay.GCPServiceConnection{
				ProjectID: "acme", ServiceAccountEmail: "relay@acme.iam",
				ServiceAccountKey: "-----BEGIN PRIVATE KEY-----"}},
		{ID: "scn_3", Name: "prod-azure", ServiceType: webhookrelay.ServiceAzure,
			AzureServiceConnection: webhookrelay.AzureServiceConnection{
				TenantID: "t", ClientID: "c", ClientSecret: "super-secret"}},
	} {
		encoded, err := json.Marshal(shapeConnection(c))
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "super-secret")
		require.NotContains(t, string(encoded), "BEGIN PRIVATE KEY")
	}

	// The non-secret half is kept: the agent has to be able to say which
	// credential it used without being able to read it.
	shape := shapeConnection(&webhookrelay.ServiceConnection{
		ServiceType:          webhookrelay.ServiceAWS,
		AWSServiceConnection: webhookrelay.AWSServiceConnection{AccessKeyID: "AKIAEXAMPLE"}})
	require.Equal(t, "AKIAEXAMPLE", shape.Identity)
}

// The API returns "****" for a stored secret. Writing that back on update
// would replace a live credential with four asterisks, and the connection —
// plus every route built on it — would start failing.
func TestUpdatingWithoutASecretKeepsTheStoredOne(t *testing.T) {
	var sent webhookrelay.ServiceConnection
	api := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"id":"scn_1","name":"prod-aws","service_type":"aws",
				"aws_service_connection":{"access_key_id":"AKIAEXAMPLE","secret_access_key":"****"}}`))
			return
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
		_, _ = w.Write([]byte(`{"id":"scn_1","name":"renamed","service_type":"aws",
			"aws_service_connection":{"access_key_id":"AKIAEXAMPLE","secret_access_key":"****"}}`))
	})

	out := invoke(t, saveConnection(api), `{"id":"scn_1","name":"renamed"}`)
	require.False(t, out.Failed)
	require.Empty(t, sent.AWSServiceConnection.SecretAccessKey,
		"the redaction placeholder was written back as the credential")
	require.Equal(t, "AKIAEXAMPLE", sent.AWSServiceConnection.AccessKeyID,
		"the non-secret half must be carried over")
}

// Slack and Discord webhook URLs are themselves the credential — anyone
// holding one can post to the channel — so the projection names them without
// quoting them.
func TestChatWebhookURLIsNamedNotQuoted(t *testing.T) {
	shape := shapeCloudOutput(&webhookrelay.ServiceConnectionOutput{
		ID: "o-1", Name: "alerts",
		ServiceConnectionOutputType: webhookrelay.ServiceConnectionOutputTypeSlack,
		SlackOutput:                 &webhookrelay.SlackOutput{WebhookURL: "https://hooks.slack.com/services/T/B/XXXX"},
	})
	encoded, err := json.Marshal(shape)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "hooks.slack.com")
	require.Contains(t, shape.Target, "webhook URL")
}

// A cloud route carries a function id like any other route. Leaving them out
// of the bucket projection made a function attached to one look unreferenced
// — the same failure as omitting response_function_id.
func TestBucketProjectionIncludesCloudRoutesAndTheirFunctions(t *testing.T) {
	shape := shapeBucket(&webhookrelay.Bucket{
		ID: "b-1", Name: "orders",
		ServiceConnectionInputs: []*webhookrelay.ServiceConnectionInput{{
			ID: "sci-1", Name: "queue", FunctionID: "fn-in",
			ServiceConnectionInputType: webhookrelay.ServiceConnectionInputTypeAWSSQS,
			AWSSQSInput:                webhookrelay.AWSSQSInput{QueueURL: "https://sqs.eu-west-1/orders"},
		}},
		ServiceConnectionOutputs: []*webhookrelay.ServiceConnectionOutput{{
			ID: "sco-1", Name: "archive", FunctionID: "fn-out",
			ServiceConnectionOutputType: webhookrelay.ServiceConnectionOutputTypeAWSS3,
			AWSS3Output:                 &webhookrelay.AWSS3Output{BucketName: "acme-archive", Prefix: "orders"},
		}},
	})
	require.Len(t, shape.CloudInputs, 1)
	require.Len(t, shape.CloudOutputs, 1)
	require.Equal(t, "fn-in", shape.CloudInputs[0].FunctionID)
	require.Equal(t, "fn-out", shape.CloudOutputs[0].FunctionID)
	require.Equal(t, "https://sqs.eu-west-1/orders", shape.CloudInputs[0].Target)
	require.Equal(t, "acme-archive/orders", shape.CloudOutputs[0].Target)
}

// Cloud routes are routing; only the credential is its own domain. Getting
// this backwards would let any session that may configure routing write a
// cloud credential.
func TestCloudRoutesAreRoutingAndOnlyCredentialsAreNot(t *testing.T) {
	api, err := webhookrelay.NewWithAPIKey("sk-test", webhookrelay.WithHTTPClient(&http.Client{}))
	require.NoError(t, err)
	needs := map[string]harness.Scope{}
	for _, tool := range Tools(api, Options{Connections: true, Destructive: true}) {
		needs[tool.Name] = tool.Needs
	}
	for name, want := range map[string]harness.Scope{
		"relay_connections":         harness.Need(DomainConnections, harness.See),
		"relay_save_connection":     harness.Need(DomainConnections, harness.Change),
		"relay_delete_connection":   harness.Need(DomainConnections, harness.Drop),
		"relay_cloud_routes":        harness.Need(harness.DomainRouting, harness.See),
		"relay_create_cloud_input":  harness.Need(harness.DomainRouting, harness.Change),
		"relay_create_cloud_output": harness.Need(harness.DomainRouting, harness.Change),
		"relay_delete_cloud_input":  harness.Need(harness.DomainRouting, harness.Drop),
		"relay_delete_cloud_output": harness.Need(harness.DomainRouting, harness.Drop),
	} {
		require.Equal(t, want, needs[name], "%s", name)
	}
}

// An account using none of this pays nothing for it.
func TestCloudToolsAreAbsentUnlessRequested(t *testing.T) {
	api, err := webhookrelay.NewWithAPIKey("sk-test", webhookrelay.WithHTTPClient(&http.Client{}))
	require.NoError(t, err)
	for _, tool := range Tools(api, Options{Destructive: true}) {
		require.NotEqual(t, DomainConnections, tool.Needs.Domain, "%s leaked in", tool.Name)
		require.NotContains(t, tool.Name, "cloud")
	}
}

// A cloud kind that needs a connection must say so rather than sending an
// unusable request the API rejects with less context.
func TestCloudRouteRefusesToGuessAConnection(t *testing.T) {
	out := invoke(t, createCloudInput(nil), `{"bucket":"orders","name":"q","kind":"aws_sqs"}`)
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "relay_connections")

	// Email needs none, so it must not demand one.
	out = invoke(t, createCloudOutput(nil), `{"bucket":"orders","name":"alerts","kind":"slack"}`)
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "webhook_url is required")
}

// The bucket listing already carries every cloud route, so a purpose that
// tells the model to double-check per bucket costs one request each across the
// account. On 129 buckets that fan-out exhausted the turn's token budget
// before the question was answered.
func TestCloudRoutePurposeDoesNotInviteAFanOut(t *testing.T) {
	require.Contains(t, listCloudRoutes(nil).Purpose, "already include every")
	require.Contains(t, listCloudRoutes(nil).Purpose, "per bucket across an account")
	// And the listing has to advertise what it carries, or the model has no
	// reason to believe it.
	require.Contains(t, listBuckets(nil).Purpose, "cloud routes")
	require.Contains(t, listBuckets(nil).Purpose, "response_function_id")
}
