package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	harness "github.com/webhookrelay/agent-server-harness"
)

// Without a key the search and research tools must be absent, not broken: a
// tool that always fails is worse than one that does not exist, because the
// model plans around it.
func TestExaToolsExistOnlyWithAKey(t *testing.T) {
	names := func(opts Options) []string {
		var out []string
		for _, tool := range Tools(opts) {
			out = append(out, tool.Name)
		}
		return out
	}
	assert.Equal(t, []string{"web_read"}, names(Options{}))
	assert.Equal(t, []string{"web_read", "web_search", "web_research"},
		names(Options{ExaAPIKey: "k"}))
}

// exaServer records the request Exa would have received and replies with body.
// The tools take their endpoint as a parameter precisely so tests can stand a
// local server in for api.exa.ai without touching the SSRF-guarded client.
func exaServer(t *testing.T, body string) (*httptest.Server, *map[string]any) {
	t.Helper()
	captured := &map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "secret", r.Header.Get("x-api-key"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(captured))
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, captured
}

func TestSearchSendsTheQueryAndShapesResults(t *testing.T) {
	srv, captured := exaServer(t, `{"results":[
		{"title":"Orders webhook","url":"https://shopify.dev/webhooks","summary":"Lists payload fields."},
		{"title":"API reference","url":"https://shopify.dev/api"}
	]}`)

	tool := searchTool(srv.Client(), "secret", srv.URL)
	out, err := tool.Invoke(context.Background(),
		json.RawMessage(`{"query":"Shopify orders/create payload","results":50,"summary":"which fields?"}`))
	require.NoError(t, err)
	require.False(t, out.Failed, out.Body)

	assert.Equal(t, "Shopify orders/create payload", (*captured)["query"])
	assert.Equal(t, float64(10), (*captured)["numResults"], "result count must clamp to 10")
	contents := (*captured)["contents"].(map[string]any)
	assert.Equal(t, map[string]any{"query": "which fields?"}, contents["summary"])

	assert.Contains(t, out.Body, untrustedBanner)
	assert.Contains(t, out.Body, "https://shopify.dev/webhooks")
	assert.Contains(t, out.Label, "2 results")
}

func TestSearchWithoutASummaryAsksForNone(t *testing.T) {
	srv, captured := exaServer(t, `{"results":[{"title":"t","url":"https://example.com"}]}`)

	out, err := searchTool(srv.Client(), "secret", srv.URL).Invoke(context.Background(),
		json.RawMessage(`{"query":"anything"}`))
	require.NoError(t, err)
	require.False(t, out.Failed, out.Body)

	contents := (*captured)["contents"].(map[string]any)
	assert.NotContains(t, contents, "summary")
	assert.Equal(t, float64(5), (*captured)["numResults"])
}

func TestResearchReturnsTheAnswerWithItsSources(t *testing.T) {
	srv, captured := exaServer(t, `{
		"answer":"Stripe signs webhooks with an HMAC-SHA256 Stripe-Signature header.",
		"citations":[{"title":"Webhook signatures","url":"https://docs.stripe.com/webhooks/signatures","text":"never surfaced"}]
	}`)

	tool := researchTool(srv.Client(), "secret", srv.URL)
	out, err := tool.Invoke(context.Background(),
		json.RawMessage(`{"query":"How does Stripe sign webhook payloads?"}`))
	require.NoError(t, err)
	require.False(t, out.Failed, out.Body)

	assert.Equal(t, "How does Stripe sign webhook payloads?", (*captured)["query"])
	assert.Contains(t, out.Body, untrustedBanner)
	assert.Contains(t, out.Body, "HMAC-SHA256")
	assert.Contains(t, out.Body, "Sources:\n- Webhook signatures — https://docs.stripe.com/webhooks/signatures")
	assert.NotContains(t, out.Body, "never surfaced", "citation page text must stay out of the context")
}

func TestExaToolsRequireAQuery(t *testing.T) {
	srv, _ := exaServer(t, `{}`)
	tools := []harness.Tool{
		searchTool(srv.Client(), "secret", srv.URL),
		researchTool(srv.Client(), "secret", srv.URL),
	}
	for _, tool := range tools {
		out, err := tool.Invoke(context.Background(), json.RawMessage(`{"query":"  "}`))
		require.NoError(t, err)
		assert.True(t, out.Failed, "%s accepted a blank query", tool.Name)
	}
}

func TestExaFailuresBecomeProblemsTheModelCanReact(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	search, err := searchTool(srv.Client(), "secret", srv.URL).Invoke(context.Background(),
		json.RawMessage(`{"query":"q"}`))
	require.NoError(t, err, "an HTTP failure is the model's problem, not the harness's")
	assert.True(t, search.Failed)
	assert.Contains(t, search.Body, "429")

	research, err := researchTool(srv.Client(), "secret", srv.URL).Invoke(context.Background(),
		json.RawMessage(`{"query":"q"}`))
	require.NoError(t, err)
	assert.True(t, research.Failed)
	assert.Contains(t, research.Body, "429")
}

func TestResearchWithNoAnswerSuggestsTheNextTool(t *testing.T) {
	srv, _ := exaServer(t, `{"answer":"","citations":[]}`)
	out, err := researchTool(srv.Client(), "secret", srv.URL).Invoke(context.Background(),
		json.RawMessage(`{"query":"q"}`))
	require.NoError(t, err)
	assert.False(t, out.Failed)
	assert.Contains(t, out.Body, "web_search")
}
