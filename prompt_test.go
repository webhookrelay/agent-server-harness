package harness

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPromptIncludesHostIdentityVerbatim(t *testing.T) {
	identity := "You are Acme Support. Canonical knowledge starts at the product source configured in knowledge_index."
	prompt := BuildPrompt(Brief{Grant: Advisor, Identity: identity})
	require.Contains(t, prompt, "## Host identity\n\n"+identity)
	require.Equal(t, 1, strings.Count(prompt, identity))
}

func TestPromptDiscouragesRepeatedReadsAndEphemeralWorkspaceChurn(t *testing.T) {
	prompt := BuildPrompt(Brief{Grant: Assistant, Workspace: true})
	require.Contains(t, prompt, "do not repeat a read or documentation")
	require.Contains(t, prompt, "list or write scratch files")
	require.Contains(t, prompt, "do not add optional fields")
	require.Contains(t, prompt, "One passing realistic example is enough")
}
