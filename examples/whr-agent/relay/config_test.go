package relay

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// A configuration variable is a credential. The value must not reach the model,
// the summary, or anything a host logs from either.
func TestFunctionConfigListingCarriesKeysAndNeverValues(t *testing.T) {
	api := fakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"key":"SLACK_TOKEN","value":"xoxb-super-secret","created_at":1735689600,"updated_at":1735689600},
			{"key":"API_HOST","value":"https://example.test","created_at":1735689600,"updated_at":1735689600}
		]`))
	})

	out := invoke(t, listFunctionConfig(api), `{"function_id":"fn-1"}`)
	require.False(t, out.Failed)
	require.Contains(t, out.Body, "SLACK_TOKEN")
	require.NotContains(t, out.Body, "xoxb-super-secret")
	require.NotContains(t, out.Label, "xoxb-super-secret")
}

func TestSettingFunctionConfigDoesNotEchoTheValueBack(t *testing.T) {
	api := fakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(
			`{"key":"SLACK_TOKEN","value":"xoxb-super-secret","created_at":1735689600,"updated_at":1735689600}`))
	})

	out := invoke(t, setFunctionConfig(api), `{"function_id":"fn-1","key":"SLACK_TOKEN","value":"xoxb-super-secret"}`)
	require.False(t, out.Failed)
	require.NotContains(t, out.Body, "xoxb-super-secret")
	require.NotContains(t, out.Label, "xoxb-super-secret")
	require.Contains(t, out.Body, `cfg.get("SLACK_TOKEN")`)
}

// An empty list is an answer, not an error: it is the explanation for a
// function behaving as though its token were blank.
func TestEmptyFunctionConfigExplainsTheSymptom(t *testing.T) {
	api := fakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	out := invoke(t, listFunctionConfig(api), `{"function_id":"fn-1"}`)
	require.False(t, out.Failed)
	require.Contains(t, out.Body, "cfg.get()")
}

// The API answers some requests with the dashboard page rather than JSON, so
// the SDK reports a parse error instead of a status. Read literally that looks
// like a missing resource, and the agent goes hunting for something that was
// never the problem — a wasted turn, and a wrong explanation to the user.
func TestAWebPageResponseIsNotReportedAsAMissingResource(t *testing.T) {
	api := fakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><title>Webhook-Relay</title></html>`))
	})

	out := invoke(t, listFunctionConfig(api), `{"function_id":"fn-1"}`)
	require.True(t, out.Failed)
	require.Contains(t, out.Body, "returned a web page instead of data")
	require.Contains(t, out.Label, "not authenticated")
	require.NotContains(t, out.Body, "list the resource first")
	// Both causes are named: a refused credential, and an endpoint that does
	// not serve this credential type — /v1/user/info does neither for a
	// key/secret pair, and calling that "not authenticated" was wrong.
	require.Contains(t, out.Body, "does not serve them")
}
