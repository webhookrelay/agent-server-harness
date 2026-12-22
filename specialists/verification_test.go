package specialists

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
)

func TestNewRejectsSiblingSpecialistAndDelegationToolInKit(t *testing.T) {
	noop := func(context.Context, json.RawMessage) (harness.Output, error) { return harness.Say("ok"), nil }
	prompt := func(harness.Grant) string { return "prompt" }

	kitWithSibling, err := harness.NewKit([]harness.Tool{{
		Name: "spec_b", Purpose: "sibling", Params: harness.NoParams(),
		Needs: harness.Need(harness.DomainRouting, harness.See), Invoke: noop,
	}})
	require.NoError(t, err)

	plainKit, err := harness.NewKit([]harness.Tool{{
		Name: "read_one", Purpose: "read", Params: harness.NoParams(),
		Needs: harness.Need(harness.DomainRouting, harness.See), Invoke: noop,
	}})
	require.NoError(t, err)

	_, err = New(Config{
		Provider: harnesstest.Script(),
		Specialists: []Specialist{
			{Name: "spec_a", Purpose: "a", Needs: harness.Need(harness.DomainRouting, harness.See), Ceiling: harness.Advisor, Kit: kitWithSibling, Prompt: prompt},
			{Name: "spec_b", Purpose: "b", Needs: harness.Need(harness.DomainRouting, harness.See), Ceiling: harness.Advisor, Kit: plainKit, Prompt: prompt},
		},
	})
	require.ErrorContains(t, err, "sibling specialist")

	kitWithDelegate, err := harness.NewKit([]harness.Tool{{
		Name: "delegate_research", Purpose: "delegate", Params: harness.NoParams(),
		Needs: harness.Need(harness.DomainAgents, harness.Run), Invoke: noop,
	}})
	require.NoError(t, err)

	_, err = New(Config{
		Provider: harnesstest.Script(),
		Specialists: []Specialist{
			{Name: "spec_a", Purpose: "a", Needs: harness.Need(harness.DomainRouting, harness.See), Ceiling: harness.Advisor, Kit: kitWithDelegate, Prompt: prompt},
		},
	})
	require.ErrorContains(t, err, "delegation tool")
}
