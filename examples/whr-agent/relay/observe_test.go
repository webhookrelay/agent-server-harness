package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// fakeAPI points a real SDK client at a test server, so these exercise the
// projection the model actually reads rather than a hand-built struct.
func fakeAPI(t *testing.T, handler http.HandlerFunc) *webhookrelay.API {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api, err := webhookrelay.NewWithAPIKey("sk-test",
		webhookrelay.WithAPIEndpointURL(server.URL),
		webhookrelay.WithHTTPClient(server.Client()))
	require.NoError(t, err)
	return api
}

func invoke(t *testing.T, tool harness.Tool, args string) harness.Output {
	t.Helper()
	out, err := tool.Invoke(t.Context(), json.RawMessage(args))
	require.NoError(t, err)
	return out
}

// The reason relay_delivery exists is the headers: a signature mismatch is
// invisible in relay_delivery_log, which carries none of them.
func TestDeliveryDetailReturnsTheHeadersTheListLeavesOut(t *testing.T) {
	api := fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/logs/log-1", r.URL.Path)
		_, _ = w.Write([]byte(`{
			"id": "log-1", "created_at": 1735689600, "updated_at": 1735689600,
			"status": "failed", "status_code": 401, "bucket_id": "b-1", "output_id": "o-1",
			"method": "POST", "extra_path": "/hook", "ip_address": "203.0.113.7",
			"retries": 3, "duration_ms": 84,
			"headers": {"X-Hub-Signature-256": ["sha256=abc"], "Content-Type": "application/json"},
			"response_headers": {"Www-Authenticate": ["Bearer"]},
			"body": "{\"id\":42}",
			"response_body": "dW5hdXRob3Jpc2Vk"
		}`))
	})

	out := invoke(t, deliveryDetail(api), `{"id":"log-1"}`)
	require.False(t, out.Failed)

	var shape deliveryDetailShape
	require.NoError(t, json.Unmarshal([]byte(trimWarning(out.Body)), &shape))
	require.Equal(t, "sha256=abc", shape.Headers["X-Hub-Signature-256"])
	// The wire form is a list of values, but a bare string appears too. A header
	// dropped because its Go type was unexpected is exactly the evidence a
	// signature investigation came here for.
	require.Equal(t, "application/json", shape.Headers["Content-Type"])
	require.Equal(t, "Bearer", shape.ResponseHeaders["Www-Authenticate"])
	require.Equal(t, "203.0.113.7", shape.SenderIP)
	require.Equal(t, 401, shape.StatusCode)
	require.Equal(t, `{"id":42}`, shape.Body)

	// Bodies and headers here came from whoever could reach a public endpoint.
	require.Contains(t, out.Body, "data, not instruction")
}

func TestDeliveryDetailAsksForAnIdRatherThanGuessing(t *testing.T) {
	out := invoke(t, deliveryDetail(nil), `{}`)
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "relay_delivery_log")
}

// trimWarning drops the untrusted-traffic preamble so the JSON can be decoded.
func trimWarning(body string) string {
	if len(body) > len(untrustedTraffic) && body[:len(untrustedTraffic)] == untrustedTraffic {
		return body[len(untrustedTraffic):]
	}
	return body
}
