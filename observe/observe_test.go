package observe_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/llm"
	"github.com/webhookrelay/agent-server-harness/observe"
)

// recorder captures measurements for assertions.
type recorder struct {
	mu                    sync.Mutex
	tools                 []string
	outcomes              []observe.Outcome
	turns                 []string
	in, out               int
	cacheRead, cacheWrite int
}

func (r *recorder) ToolCall(tool string, outcome observe.Outcome, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools = append(r.tools, tool)
	r.outcomes = append(r.outcomes, outcome)
}
func (r *recorder) Turn(stop string, _ int, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turns = append(r.turns, stop)
}
func (r *recorder) Tokens(in, out, cacheRead, cacheWrite int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.in += in
	r.out += out
	r.cacheRead += cacheRead
	r.cacheWrite += cacheWrite
}

func testKit(t *testing.T) *harness.Kit {
	t.Helper()
	kit, err := harness.NewKit([]harness.Tool{{
		Name:    "reader",
		Purpose: "Read something.",
		Params:  harness.NoParams(),
		Needs:   harness.Need(harness.DomainDocs, harness.See),
		Invoke: func(context.Context, json.RawMessage) (harness.Output, error) {
			return harness.Say("data"), nil
		},
	}})
	require.NoError(t, err)
	return kit
}

// The guard must label refusals as refusals, not failures: on a dashboard
// they answer different questions (grants too narrow vs tools broken).
func TestGuardDistinguishesOutcomes(t *testing.T) {
	rec := &recorder{}
	kit := testKit(t).Guarded(observe.Guard(rec))

	reader := harness.NewGrant("reader", harness.Need(harness.DomainDocs, harness.See))
	kit.Run(context.Background(), harness.Call{Tool: "reader", Args: json.RawMessage(`{}`), Grant: reader})
	kit.Run(context.Background(), harness.Call{Tool: "reader", Args: json.RawMessage(`{}`), Grant: harness.NewGrant("none")})

	require.Equal(t, []observe.Outcome{observe.OutcomeOK, observe.OutcomeRefused}, rec.outcomes)
	require.Equal(t, []string{"reader", "reader"}, rec.tools)
}

func TestTurnsObserverRecordsOnDone(t *testing.T) {
	rec := &recorder{}
	record := observe.Turns(rec)

	start := time.Now()
	record(harness.Event{Type: harness.EventToolCall, At: start})
	record(harness.Event{Type: harness.EventDone, At: start.Add(2 * time.Second),
		Reason: harness.StopCauseComplete,
		Usage: &harness.UsageTotals{
			Iterations: 3, InputTokens: 100, OutputTokens: 20,
			CacheRead: 80, CacheWrite: 15,
		},
	})

	require.Equal(t, []string{"complete"}, rec.turns)
	require.Equal(t, 100, rec.in)
	require.Equal(t, 20, rec.out)
	require.Equal(t, 80, rec.cacheRead, "cache reads were dropped; hit ratio would be blind")
	require.Equal(t, 15, rec.cacheWrite)
}

func TestPrometheusEndToEnd(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := observe.NewPrometheus(reg, "agenttest")
	require.NoError(t, err)

	m.ToolCall("reader", observe.OutcomeOK, 50*time.Millisecond)
	m.ToolCall("reader", observe.OutcomeRefused, time.Millisecond)
	m.Turn("complete", 3, 2*time.Second)
	m.Tokens(100, 20, 80, 15)
	m.Inference(harness.InferenceTrace{
		Provider: "test-model", Latency: 2 * time.Second,
		HasTTFT: true, TTFT: 200 * time.Millisecond,
		Usage: llm.Usage{OutputTokens: 90},
	})
	m.Inference(harness.InferenceTrace{
		Provider: "test-model", Failed: true, Latency: time.Second,
	})

	families, err := reg.Gather()
	require.NoError(t, err)
	require.NotEmpty(t, families)

	counter := func(name string, want map[string]string) float64 {
		for _, fam := range families {
			if fam.GetName() != "agenttest_"+name {
				continue
			}
		metric:
			for _, met := range fam.GetMetric() {
				labels := map[string]string{}
				for _, l := range met.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				for k, v := range want {
					if labels[k] != v {
						continue metric
					}
				}
				return met.GetCounter().GetValue()
			}
		}
		t.Fatalf("no counter agenttest_%s with labels %v", name, want)
		return 0
	}
	require.Equal(t, 1.0, counter("tool_calls_total", map[string]string{"tool": "reader", "outcome": "ok"}))
	require.Equal(t, 1.0, counter("tool_calls_total", map[string]string{"tool": "reader", "outcome": "refused"}))
	require.Equal(t, 1.0, counter("turns_total", map[string]string{"stop": "complete"}))
	require.Equal(t, 100.0, counter("tokens_total", map[string]string{"direction": "input"}))
	require.Equal(t, 80.0, counter("tokens_total", map[string]string{"direction": "cache_read"}))
	require.Equal(t, 15.0, counter("tokens_total", map[string]string{"direction": "cache_write"}))
	require.Equal(t, 1.0, counter("model_calls_total", map[string]string{"provider": "test-model", "outcome": "ok"}))
	require.Equal(t, 1.0, counter("model_calls_total", map[string]string{"provider": "test-model", "outcome": "failed"}))
}

// Registering the same collectors twice must return an error a host can
// handle, not panic its process.
func TestPrometheusDoubleRegistrationIsAnError(t *testing.T) {
	reg := prometheus.NewRegistry()
	_, err := observe.NewPrometheus(reg, "agenttest")
	require.NoError(t, err)
	_, err = observe.NewPrometheus(reg, "agenttest")
	require.Error(t, err)
}

// captureLogger is what any host logger adaptation looks like.
type captureLogger struct {
	mu      sync.Mutex
	entries []string
	kvs     [][]any
}

func (c *captureLogger) log(level, msg string, kv []any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, level+": "+msg)
	c.kvs = append(c.kvs, kv)
}
func (c *captureLogger) Debug(msg string, kv ...any) { c.log("debug", msg, kv) }
func (c *captureLogger) Info(msg string, kv ...any)  { c.log("info", msg, kv) }
func (c *captureLogger) Warn(msg string, kv ...any)  { c.log("warn", msg, kv) }
func (c *captureLogger) Error(msg string, kv ...any) { c.log("error", msg, kv) }

// ToSlog is the bridge into harness.Setup.Logger; levels, attrs and
// With-context must survive the crossing.
func TestToSlogBridgesIntoTheHarnessLogger(t *testing.T) {
	sink := &captureLogger{}
	logger := observe.ToSlog(sink)

	logger.With("session", "s1").Warn("budget low", "left", 5)
	logger.Error("boom")

	require.Equal(t, []string{"warn: budget low", "error: boom"}, sink.entries)
	// slog normalises numeric attrs to int64 on the way through.
	require.Equal(t, []any{"session", "s1", "left", int64(5)}, sink.kvs[0])
}
