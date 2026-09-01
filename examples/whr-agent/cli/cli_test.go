package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/webhookrelay/agent-server-harness/llm"
)

// Resuming a conversation that cannot exist is a mistake worth naming. The
// alternative — silently starting a fresh one under a different id — looks
// like the agent forgot everything.
func TestResumingWithoutAStoreIsRefusedRatherThanIgnored(t *testing.T) {
	for _, o := range []options{{resume: true}, {session: "abc"}} {
		_, _, err := o.conversation()
		require.ErrorContains(t, err, "need -db")
	}
}

func TestResumeAndSessionAreMutuallyExclusive(t *testing.T) {
	o := options{db: filepath.Join(t.TempDir(), "relay.db"), resume: true, session: "abc"}
	_, _, err := o.conversation()
	require.ErrorContains(t, err, "not both")
}

func TestResumingAnEmptyStoreSaysSoInsteadOfStartingOver(t *testing.T) {
	o := options{db: filepath.Join(t.TempDir(), "relay.db"), resume: true}
	_, _, err := o.conversation()
	require.ErrorContains(t, err, "no conversations yet")
}

// Without -db everything stays in memory, which is the default and must not
// quietly create a file.
func TestNoDatabaseMeansNoStore(t *testing.T) {
	store, id, err := (&options{}).conversation()
	require.NoError(t, err)
	require.Nil(t, store)
	require.Empty(t, id)
}

func TestAnExplicitSessionIdIsCarriedThrough(t *testing.T) {
	o := options{db: filepath.Join(t.TempDir(), "relay.db"), session: "conversation-7"}
	store, id, err := o.conversation()
	require.NoError(t, err)
	require.NotNil(t, store)
	require.Equal(t, "conversation-7", id)
}

// -file is read by the CLI with the operator's own permissions; the agent
// never opens anything. The name the agent sees defaults to a files/ prefix so
// a seeded upload cannot be mistaken for a note the agent wrote.
func TestSeededFilesAreNamedForTheAgentNotTheDisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "order.json")
	require.NoError(t, writeFile(path, `{"id":1}`))

	name, content, err := readSeed(path)
	require.NoError(t, err)
	require.Equal(t, "files/order.json", name)
	require.Equal(t, `{"id":1}`, content)

	name, _, err = readSeed(path + ":sample.json")
	require.NoError(t, err)
	require.Equal(t, "sample.json", name)
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

// Reasoning-effort names belong to the endpoint, not to us. A vLLM deployment
// rejected "high" outright — it offers xhigh, medium and low — so an unset
// -effort must be forwarded as unset rather than as Anthropic's vocabulary.
func TestEffortIsNotDefaultedOntoAThirdPartyEndpoint(t *testing.T) {
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},` +
			`"finish_reason":"stop"}],"usage":{}}`))
	}))
	defer server.Close()

	provider, err := (&options{baseURL: server.URL, model: "qwen3.8-flash-next"}).provider()
	require.NoError(t, err)
	_, err = provider.Infer(t.Context(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}}})
	require.NoError(t, err)

	require.NotContains(t, sent, "reasoning_effort",
		"an effort we invented was sent to a server that never offered it")
}

// Explicitly asking for one still forwards it, whatever the server calls it.
func TestAnExplicitEffortIsForwardedVerbatim(t *testing.T) {
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"},` +
			`"finish_reason":"stop"}],"usage":{}}`))
	}))
	defer server.Close()

	provider, err := (&options{baseURL: server.URL, model: "m", effort: "xhigh"}).provider()
	require.NoError(t, err)
	_, err = provider.Infer(t.Context(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}}})
	require.NoError(t, err)
	require.Equal(t, "xhigh", sent["reasoning_effort"])
}

// Anthropic's vocabulary is known, so that path keeps its default.
func TestAnthropicKeepsItsEffortDefault(t *testing.T) {
	provider, err := (&options{model: "claude-opus-5"}).provider()
	require.NoError(t, err)
	require.Equal(t, "anthropic/claude-opus-5", provider.Name())
}

// A base URL selects the OpenAI-compatible provider and its absence selects
// Anthropic. Selecting on the URL rather than a -provider name is what keeps
// the two in step: there is no way to name one and configure the other.
func TestBaseURLSelectsTheProvider(t *testing.T) {
	openai, err := (&options{baseURL: "http://lab.invalid/v1", model: "qwen3.8-flash-next"}).provider()
	require.NoError(t, err)
	require.Equal(t, "openai-compat/qwen3.8-flash-next", openai.Name())

	anthropic, err := (&options{model: "claude-opus-5"}).provider()
	require.NoError(t, err)
	require.Equal(t, "anthropic/claude-opus-5", anthropic.Name())
}

// The endpoint routes by model name, so an unnamed model would be a request
// the server rejects rather than a default it fills in.
func TestBaseURLWithoutAModelIsRefused(t *testing.T) {
	_, err := (&options{baseURL: "http://lab.invalid/v1"}).provider()
	require.ErrorContains(t, err, "needs -model")
}

// EVAL_LLM_* is accepted so `source .env` — the lab endpoint the evals already
// use — is enough to point the CLI at a local model.
func TestLabEnvironmentIsAcceptedAsAModelDefault(t *testing.T) {
	t.Setenv("EVAL_LLM_BASE_URL", "http://lab.invalid/v1")
	require.Equal(t, "http://lab.invalid/v1", envOr("", "LLM_BASE_URL", "EVAL_LLM_BASE_URL"))

	// The unprefixed name wins, so a deliberate override is not shadowed by a
	// stale .env still sourced in the shell.
	t.Setenv("LLM_BASE_URL", "http://chosen.invalid/v1")
	require.Equal(t, "http://chosen.invalid/v1", envOr("", "LLM_BASE_URL", "EVAL_LLM_BASE_URL"))
}

// Half a key pair cannot authenticate. Falling through to RELAY_API_KEY would
// turn a typo into a 401 in the middle of a conversation.
func TestHalfAKeyPairIsRefusedRatherThanIgnored(t *testing.T) {
	t.Setenv("RELAY_KEY", "key-only")
	t.Setenv("RELAY_SECRET", "")
	t.Setenv("RELAY_API_KEY", "token")
	_, err := relayClient()
	require.ErrorContains(t, err, "must both be set")
}

func TestBothCredentialFormsBuildAClient(t *testing.T) {
	t.Setenv("RELAY_API_KEY", "")
	t.Setenv("RELAY_KEY", "key")
	t.Setenv("RELAY_SECRET", "secret")
	api, err := relayClient()
	require.NoError(t, err)
	require.NotNil(t, api)

	t.Setenv("RELAY_KEY", "")
	t.Setenv("RELAY_SECRET", "")
	t.Setenv("RELAY_API_KEY", "token")
	api, err = relayClient()
	require.NoError(t, err)
	require.NotNil(t, api)
}

func TestMissingCredentialsNameBothForms(t *testing.T) {
	for _, name := range []string{"RELAY_KEY", "RELAY_SECRET", "RELAY_API_KEY"} {
		t.Setenv(name, "")
	}
	_, err := relayClient()
	require.ErrorContains(t, err, "RELAY_KEY and RELAY_SECRET")
	require.ErrorContains(t, err, "RELAY_API_KEY")
}
