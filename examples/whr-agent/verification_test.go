package whragent_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
	whragent "github.com/webhookrelay/agent-server-harness/examples/whr-agent"
	"github.com/webhookrelay/agent-server-harness/examples/whr-agent/relay"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
)

func TestLockedGrantIsNeverEscalated(t *testing.T) {
	agent := build(t, whragent.Config{
		Grant:       harness.Locked,
		Connections: true,
		CodeMode:    true,
		Destructive: true,
	})
	require.True(t, agent.Grant().Empty(), "explicit Locked grant must fail closed, got %s", agent.Grant())
	require.Empty(t, agent.Kit().Available(agent.Grant()))
}

func TestConnectionsDoesNotEscalateAdvisorOrAssistant(t *testing.T) {
	advisor := build(t, whragent.Config{
		Grant:       harness.Advisor,
		Connections: true,
		Destructive: true,
	})
	require.True(t, advisor.Grant().Permits(harness.Need(relay.DomainConnections, harness.See)))
	require.False(t, advisor.Grant().Permits(harness.Need(relay.DomainConnections, harness.Change)),
		"Advisor must never receive connections:change")
	require.False(t, advisor.Grant().Permits(harness.Need(relay.DomainConnections, harness.Drop)),
		"Advisor must never receive connections:drop")

	assistant := build(t, whragent.Config{
		Grant:       harness.Assistant,
		Connections: true,
		Destructive: true,
	})
	require.True(t, assistant.Grant().Permits(harness.Need(relay.DomainConnections, harness.See|harness.Change)))
	require.False(t, assistant.Grant().Permits(harness.Need(relay.DomainConnections, harness.Drop)),
		"Assistant must never receive connections:drop")

	custodian := build(t, whragent.Config{
		Grant:       harness.Custodian,
		Connections: true,
		Destructive: true,
	})
	require.True(t, custodian.Grant().Permits(harness.Need(relay.DomainConnections, harness.See|harness.Change|harness.Drop)))
}

func TestConversationsStartedFromOneAgentHaveIsolatedWorkspaces(t *testing.T) {
	agent := build(t, whragent.Config{
		Provider: harnesstest.Script(harnesstest.Text("ok")),
		Files:    map[string]string{"seed.txt": "shared-seed"},
	})

	conv1, err := agent.Start(t.Context(), "conv-1")
	require.NoError(t, err)
	defer conv1.Close()

	conv2, err := agent.Start(t.Context(), "conv-2")
	require.NoError(t, err)
	defer conv2.Close()

	require.NoError(t, conv1.Workspace.Write("secret.txt", "only-in-conv-1"))
	_, err = conv2.Workspace.Read("secret.txt")
	require.Error(t, err, "conv-1 workspace write must not leak into conv-2")

	// Both conversations still receive the host-seeded template files.
	e1, err := conv1.Workspace.Read("seed.txt")
	require.NoError(t, err)
	require.Equal(t, "shared-seed", e1.Content)
	e2, err := conv2.Workspace.Read("seed.txt")
	require.NoError(t, err)
	require.Equal(t, "shared-seed", e2.Content)
}
