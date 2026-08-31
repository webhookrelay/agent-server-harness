package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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
