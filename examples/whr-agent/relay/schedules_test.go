package relay

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	webhookrelay "github.com/webhookrelay/webhookrelay-go"
)

// A schedule's headers are where its credential lives — a real account had
// {"Authorization": "Bearer ..."} on a heartbeat cron. The projection has no
// headers field at all, so there is no path by which one reaches the model,
// the context window, or a stored transcript.
func TestScheduleProjectionCarriesNoHeaders(t *testing.T) {
	shape := shapeSchedule(&webhookrelay.Cron{
		ID: "c-1", Name: "Regular Health Check", Enabled: true,
		Schedule: "*/5 * * * *", Timezone: "Europe/London",
		Method: "POST", Destination: "https://example.test/health",
		Payload: `{"regular":"check"}`,
		Headers: map[string][]string{"Authorization": {"Bearer my-token"}},
	})

	encoded, err := json.Marshal(shape)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "Bearer")
	require.NotContains(t, string(encoded), "Authorization")
	require.Contains(t, string(encoded), "*/5 * * * *")
}

// The listing tool must describe itself well enough to be chosen over reading
// the delivery log when the question is about recurring webhooks.
func TestSchedulePurposeNamesWhatItLists(t *testing.T) {
	require.Contains(t, listSchedules(nil).Purpose, "recurring webhooks")
}
