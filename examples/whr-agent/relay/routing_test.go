package relay

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	webhookrelay "github.com/webhookrelay/webhookrelay-go"

	harness "github.com/webhookrelay/agent-server-harness"
)

// A model used a function name here, the API stored an unattached output, and
// the model reported success. Keep the ID-only contract in both routing cues.
func TestCreateOutputMakesFunctionIDContractExplicit(t *testing.T) {
	tool := createOutput(nil)
	require.Contains(t, tool.Purpose, "function_id must be its ID, never its name")

	for _, field := range tool.Params.Fields() {
		if field.Name() == "function_id" {
			require.Contains(t, field.Description(), "ID—not its name")
			return
		}
	}
	t.Fatal("relay_create_output lost function_id")
}

func TestFunctionTestPurposeBoundsOptionalTestMatrices(t *testing.T) {
	tool := invokeFunction(nil)
	require.Contains(t, tool.Purpose, "Run exactly one realistic example")
	require.Contains(t, tool.Purpose, "user explicitly asks")
}

func TestDeliveryLogPurposeRejectsEmptyVerificationReads(t *testing.T) {
	tool := deliveryLog(nil)
	require.Contains(t, tool.Purpose, "an empty log proves nothing")
}

// An output uses a function in two independent ways: one before forwarding,
// one after delivery. The projection carried only the first, so a function
// attached solely as a response function looked unreferenced — asked which
// functions nothing used, the agent named a live one, and was confident about
// it because the only place it appeared was invisible to the tool.
func TestOutputProjectionCarriesBothFunctionSlots(t *testing.T) {
	shape := shapeOutput(&webhookrelay.Output{
		ID: "o-1", Name: "eve", Destination: "http://lead-agent:3000/eve/v1/lead-intake",
		ResponseFunctionID: "b34ba7ae-c704-4f7c-9672-a7143e8be731",
	})
	require.Equal(t, "b34ba7ae-c704-4f7c-9672-a7143e8be731", shape.ResponseFunctionID)

	encoded, err := json.Marshal(shape)
	require.NoError(t, err)
	require.Contains(t, string(encoded), "response_function_id")
}

// Reading a reference the agent cannot then change is a dead end: it can
// report the attachment but not detach it before a delete.
func TestBothOutputToolsCanSetAResponseFunction(t *testing.T) {
	for _, tool := range []harness.Tool{createOutput(nil), updateOutput(nil)} {
		var found bool
		for _, f := range tool.Params.Fields() {
			if f.Name() == "response_function_id" {
				found = true
				require.Contains(t, strings.ToLower(f.Description()), "after delivery")
			}
		}
		require.True(t, found, "%s cannot set a response function", tool.Name)
	}
}
