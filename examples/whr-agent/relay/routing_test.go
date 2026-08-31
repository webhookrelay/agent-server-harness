package relay

import (
	"testing"

	"github.com/stretchr/testify/require"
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
