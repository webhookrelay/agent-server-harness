package wait

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
)

func TestWaitCapsHugeSecondsWithoutOverflow(t *testing.T) {
	var slept time.Duration
	kit, err := harness.NewKit(Tools(Options{
		Max: 30 * time.Second,
		Sleep: func(_ context.Context, d time.Duration) error {
			slept = d
			return nil
		},
	}))
	require.NoError(t, err)

	grant := harness.NewGrant("wait", harness.Need(Domain, harness.Run))
	// 1e10 seconds overflows int64 nanoseconds if multiplied directly.
	out := kit.Run(context.Background(), harness.Call{
		Tool:  "wait",
		Args:  json.RawMessage(`{"seconds":10000000000,"reason":"poll"}`),
		Grant: grant,
	})
	require.False(t, out.Failed, out.Body)
	require.Equal(t, 30*time.Second, slept)
	require.Contains(t, out.Body, `"capped": true`)
}

func TestWaitUsesVirtualClockUnderSynctest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kit, err := harness.NewKit(Tools(Options{Max: 10 * time.Second}))
		require.NoError(t, err)
		grant := harness.NewGrant("wait", harness.Need(Domain, harness.Run))

		started := time.Now()
		out := kit.Run(context.Background(), harness.Call{
			Tool:  "wait",
			Args:  json.RawMessage(`{"seconds":4,"reason":"delivery"}`),
			Grant: grant,
		})
		require.False(t, out.Failed, out.Body)
		require.Equal(t, 4*time.Second, time.Since(started))
	})
}
