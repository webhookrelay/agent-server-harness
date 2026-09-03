package wait

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	harness "github.com/webhookrelay/agent-server-harness"
)

func fakeClock() (Options, *[]time.Duration) {
	var slept []time.Duration
	now := time.Unix(0, 0)
	return Options{
		Max: 10 * time.Second,
		Now: func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			slept = append(slept, d)
			now = now.Add(d)
			return ctx.Err()
		},
	}, &slept
}

func TestWaitSleepsForTheRequestedTime(t *testing.T) {
	opts, slept := fakeClock()
	tool := Tools(opts)[0]
	out, err := tool.Invoke(context.Background(), json.RawMessage(`{"seconds":3,"reason":"delivery in flight"}`))
	require.NoError(t, err)
	assert.False(t, out.Failed)
	assert.Equal(t, []time.Duration{3 * time.Second}, *slept)
	assert.Contains(t, out.Body, `"waited_seconds": 3`)
	assert.Contains(t, out.Label, "waited 3s")
}

func TestWaitIsCappedAndSaysSo(t *testing.T) {
	opts, slept := fakeClock()
	tool := Tools(opts)[0]
	out, err := tool.Invoke(context.Background(), json.RawMessage(`{"seconds":600}`))
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{10 * time.Second}, *slept)
	assert.Contains(t, out.Body, `"capped": true`)
	assert.Contains(t, out.Label, "capped")
}

func TestWaitRejectsNonsense(t *testing.T) {
	opts, slept := fakeClock()
	tool := Tools(opts)[0]
	for _, args := range []string{`{"seconds":0}`, `{"seconds":-2}`, `{"seconds":"soon"}`} {
		out, err := tool.Invoke(context.Background(), json.RawMessage(args))
		require.NoError(t, err)
		assert.True(t, out.Failed, args)
	}
	assert.Empty(t, *slept)
}

// A cancelled turn ends the wait immediately and the tool reports it as a
// problem, not as time served.
func TestWaitStopsWithTheTurn(t *testing.T) {
	opts, _ := fakeClock()
	opts.Sleep = func(ctx context.Context, d time.Duration) error { return errors.New("turn cancelled") }
	tool := Tools(opts)[0]
	out, err := tool.Invoke(context.Background(), json.RawMessage(`{"seconds":5}`))
	require.NoError(t, err)
	assert.True(t, out.Failed)
	assert.Contains(t, out.Body, "interrupted")
}

func TestWaitNeedsTheClockDomain(t *testing.T) {
	tool := Tools(Options{})[0]
	assert.Equal(t, harness.Need(Domain, harness.Run), tool.Needs)
	assert.False(t, harness.Assistant.Permits(tool.Needs), "waiting is opt-in, like code mode")
	kit, err := harness.NewKit(Tools(Options{}))
	require.NoError(t, err)
	assert.Len(t, kit.Available(harness.Assistant.Plus(harness.Need(Domain, harness.Run))), 1)
}
