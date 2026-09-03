package harness

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseScopeRoundTripsString(t *testing.T) {
	for _, scope := range []Scope{
		Need(DomainRouting, Change),
		Need(DomainFunctions, See|Change|Run),
		Need(Domain("connections"), Drop),
		Need(DomainLogs, Full),
	} {
		parsed, err := ParseScope(scope.String())
		require.NoError(t, err, scope.String())
		assert.Equal(t, scope, parsed)
	}
}

func TestParseScopeRejectsMalformedInput(t *testing.T) {
	for _, text := range []string{"", "routing", ":change", "routing:", "routing:delete", "routing:see+", "routing:change:see"} {
		_, err := ParseScope(text)
		assert.Error(t, err, text)
	}
}

func TestParseScopeToleratesSurroundingWhitespace(t *testing.T) {
	parsed, err := ParseScope("  routing:change\n")
	require.NoError(t, err)
	assert.Equal(t, Need(DomainRouting, Change), parsed)
}
