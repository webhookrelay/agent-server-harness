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

// "Recreate it as X" was once carried out as delete + create, killing a live
// endpoint URL. Every session that can delete — directly or by approval — is
// told to change things in place; a session that cannot delete is not given
// a rule about deleting.
func TestPromptPrefersInPlaceChangesWheneverDeletionIsPossible(t *testing.T) {
	for name, b := range map[string]Brief{
		"askable": {Grant: Assistant, Askable: Custodian},
		"direct":  {Grant: Custodian},
	} {
		p := BuildPrompt(b)
		for _, want := range []string{"Deleting is never a step in renaming", "change it in place", "ask before deleting anything"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt lacks %q", name, want)
			}
		}
	}
	if strings.Contains(BuildPrompt(Brief{Grant: Assistant}), "Deleting is never a step") {
		t.Error("a session that cannot delete should not carry the in-place rule")
	}
}

// Every session, read-only or not, is told that what it read in earlier turns
// is stale and never to act on a different resource than the one named.
func TestPromptTreatsEarlierTurnsAsStale(t *testing.T) {
	for _, g := range []Grant{Advisor, Assistant, Custodian} {
		p := BuildPrompt(Brief{Grant: g})
		for _, want := range []string{"in an earlier turn is stale", "read it again with a tool in this turn", "Never act on a different resource"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt lacks %q", g.Label(), want)
			}
		}
	}
}

func TestPromptUsesOnlyHostFunctionGuide(t *testing.T) {
	guide := "Custom Lua runtime guide"
	require.NotContains(t, BuildPrompt(Brief{Grant: Assistant}), "JSON.parse")
	require.NotContains(t, BuildPrompt(Brief{Grant: Advisor, FunctionGuide: guide}), guide)
	brief := Brief{Grant: Assistant, FunctionGuide: guide, Context: "account context"}
	prompt := BuildPrompt(brief)
	require.Equal(t, 1, strings.Count(prompt, guide))
	require.Less(t, strings.Index(prompt, guide), strings.Index(prompt, brief.Context))
	require.Equal(t, prompt, BuildPrompt(brief))
}
