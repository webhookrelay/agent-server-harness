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

// A session that can ask for deletion is told to ask, not to give up: the
// prompt must not say "you cannot delete anything" when the host installed an
// approval seam, or the agent never calls the tool the user would approve.
func TestPromptTellsTheAgentDeletionIsApprovable(t *testing.T) {
	plain := BuildPrompt(Brief{Grant: Assistant})
	if !strings.Contains(plain, "You cannot delete anything") {
		t.Fatalf("without an askable grant the prompt should say deletion is off: %q", plain)
	}

	askable := BuildPrompt(Brief{Grant: Assistant, Askable: Custodian})
	if strings.Contains(askable, "You cannot delete anything") {
		t.Fatal("an askable grant must not tell the agent deletion is impossible")
	}
	for _, want := range []string{"explicit approval", "call the deleting tool", "With the user's approval, asked for per call: functions:drop, memory:drop, routing:drop, schedules:drop."} {
		if !strings.Contains(askable, want) {
			t.Errorf("prompt lacks %q:\n%s", want, askable)
		}
	}

	// Askable that adds nothing over the grant changes nothing.
	if BuildPrompt(Brief{Grant: Custodian, Askable: Custodian}) != BuildPrompt(Brief{Grant: Custodian}) {
		t.Error("an askable grant fully covered by the grant must leave the prompt unchanged")
	}
}
