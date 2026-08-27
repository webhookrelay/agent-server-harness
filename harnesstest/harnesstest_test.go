package harnesstest_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
	"github.com/webhookrelay/agent-server-harness/llm"
)

// sampleKit is the smallest host-shaped assembly: one reader, one writer.
func sampleKit(t *testing.T) *harness.Kit {
	t.Helper()
	kit, err := harness.NewKit([]harness.Tool{
		{
			Name:    "sample_read",
			Purpose: "Read the sample value.",
			Params:  harness.NoParams(),
			Needs:   harness.Need(harness.DomainDocs, harness.See),
			Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
				return harness.Say("value"), nil
			},
		},
		{
			Name:    "sample_write",
			Purpose: "Write the sample value.",
			Params:  harness.NoParams(),
			Needs:   harness.Need(harness.DomainRouting, harness.Change),
			Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
				return harness.Say("written"), nil
			},
		},
	})
	require.NoError(t, err)
	return kit
}

// The suites validate themselves against the sample assembly — this is also
// the usage example a host copies.
func TestKitSuiteOnASampleKit(t *testing.T) {
	reader := harness.NewGrant("reader", harness.Need(harness.DomainDocs, harness.See))
	everything := reader.Plus(harness.Need(harness.DomainRouting, harness.Change))

	suite.Run(t, &harnesstest.KitSuite{
		Kit: sampleKit(t),
		Grants: map[string]harness.Grant{
			"reader":     reader,
			"everything": everything,
		},
		Expect: map[string][]string{
			"reader":     {"sample_read"},
			"everything": {"sample_read", "sample_write"},
		},
	})
}

func TestLoopSuiteAgainstTheHarness(t *testing.T) {
	suite.Run(t, &harnesstest.LoopSuite{})
}

// A guard chain must not break the loop's invariants; the suite proves it.
func TestLoopSuiteWithAGuardChain(t *testing.T) {
	suite.Run(t, &harnesstest.LoopSuite{
		Guards: []harness.Guard{
			harness.Record(func(context.Context, harness.Trace) {}),
		},
	})
}

func TestScriptedProviderRecordsAndExhausts(t *testing.T) {
	prov := harnesstest.Script(harnesstest.Text("only turn"))

	resp, err := prov.Infer(context.Background(), llm.Request{System: "s"})
	require.NoError(t, err)
	require.Equal(t, "only turn", resp.Message.Text)

	_, err = prov.Infer(context.Background(), llm.Request{})
	require.Error(t, err, "a loop asking for more turns than scripted must fail loudly")
	require.Equal(t, 2, prov.Calls())
	require.Equal(t, "s", prov.Requests()[0].System)
}

// A factory step sees the request — pi's response-factory pattern.
func TestFactoryStepsSeeTheRequest(t *testing.T) {
	prov := harnesstest.Script(func(req llm.Request) (*llm.Response, error) {
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, Text: "echo: " + req.Messages[0].Text},
			StopReason: llm.StopEndTurn,
		}, nil
	})
	resp, err := prov.Infer(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hello"}},
	})
	require.NoError(t, err)
	require.Equal(t, "echo: hello", resp.Message.Text)
}
