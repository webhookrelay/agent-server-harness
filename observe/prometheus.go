package observe

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	harness "github.com/webhookrelay/agent-server-harness"
)

// Prometheus is a Metrics implementation backed by prometheus collectors.
type Prometheus struct {
	toolCalls  *prometheus.CounterVec
	toolTime   *prometheus.HistogramVec
	turns      *prometheus.CounterVec
	turnTime   prometheus.Histogram
	iterations prometheus.Histogram
	tokens     *prometheus.CounterVec
	modelCalls *prometheus.CounterVec
	modelTime  *prometheus.HistogramVec
	ttft       *prometheus.HistogramVec
	tokenRate  *prometheus.HistogramVec
}

// NewPrometheus builds and registers the harness collectors. The namespace
// defaults to "agent"; pass prometheus.DefaultRegisterer to land on the
// process's default /metrics endpoint. Registration failure is returned, not
// panicked — a host restarting a subsystem may register twice, and that is
// its call to handle.
func NewPrometheus(reg prometheus.Registerer, namespace string) (*Prometheus, error) {
	if namespace == "" {
		namespace = "agent"
	}
	p := &Prometheus{
		toolCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "tool_calls_total",
			Help: "Tool calls by tool and outcome (ok, failed, refused).",
		}, []string{"tool", "outcome"}),
		toolTime: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "tool_call_duration_seconds",
			Help:    "Tool call latency by tool.",
			Buckets: prometheus.ExponentialBuckets(0.01, 3, 8), // 10ms .. ~22s
		}, []string{"tool"}),
		turns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "turns_total",
			Help: "Finished turns by stop cause; anything but \"complete\" was cut short.",
		}, []string{"stop"}),
		turnTime: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "turn_duration_seconds",
			Help:    "Wall-clock time per turn.",
			Buckets: prometheus.ExponentialBuckets(0.5, 2, 10), // 0.5s .. ~4m
		}),
		iterations: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "turn_iterations",
			Help:    "Model round trips per turn.",
			Buckets: prometheus.LinearBuckets(1, 2, 12),
		}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "tokens_total",
			Help: "Model tokens by direction (input, output, cache_read, cache_write). " +
				"Cache hit ratio: cache_read over prompt-shaped tokens — keep it high; " +
				"a drop usually means the prompt prefix stopped being stable.",
		}, []string{"direction"}),
		modelCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "model_calls_total",
			Help: "Model provider attempts by provider and outcome.",
		}, []string{"provider", "outcome"}),
		modelTime: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "model_call_duration_seconds",
			Help:    "End-to-end model provider latency per attempt.",
			Buckets: prometheus.ExponentialBuckets(0.1, 2, 11),
		}, []string{"provider"}),
		ttft: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "model_ttft_seconds",
			Help:    "Time to first generated token for streamed model responses.",
			Buckets: prometheus.ExponentialBuckets(0.05, 2, 11),
		}, []string{"provider"}),
		tokenRate: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "model_output_tokens_per_second",
			Help:    "Output-token generation throughput after first token.",
			Buckets: prometheus.ExponentialBuckets(1, 2, 11),
		}, []string{"provider"}),
	}
	for _, c := range []prometheus.Collector{
		p.toolCalls, p.toolTime, p.turns, p.turnTime, p.iterations, p.tokens,
		p.modelCalls, p.modelTime, p.ttft, p.tokenRate,
	} {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *Prometheus) ToolCall(tool string, outcome Outcome, elapsed time.Duration) {
	p.toolCalls.WithLabelValues(tool, string(outcome)).Inc()
	p.toolTime.WithLabelValues(tool).Observe(elapsed.Seconds())
}

func (p *Prometheus) Turn(stopCause string, iterations int, elapsed time.Duration) {
	p.turns.WithLabelValues(stopCause).Inc()
	p.turnTime.Observe(elapsed.Seconds())
	p.iterations.Observe(float64(iterations))
}

func (p *Prometheus) Tokens(input, output, cacheRead, cacheWrite int) {
	p.tokens.WithLabelValues("input").Add(float64(input))
	p.tokens.WithLabelValues("output").Add(float64(output))
	p.tokens.WithLabelValues("cache_read").Add(float64(cacheRead))
	p.tokens.WithLabelValues("cache_write").Add(float64(cacheWrite))
}

// Inference implements InferenceMetrics.
func (p *Prometheus) Inference(trace harness.InferenceTrace) {
	outcome := "ok"
	if trace.Failed {
		outcome = "failed"
	}
	p.modelCalls.WithLabelValues(trace.Provider, outcome).Inc()
	p.modelTime.WithLabelValues(trace.Provider).Observe(trace.Latency.Seconds())
	if trace.HasTTFT {
		p.ttft.WithLabelValues(trace.Provider).Observe(trace.TTFT.Seconds())
		if rate := trace.OutputTokensPerSecond(); rate > 0 {
			p.tokenRate.WithLabelValues(trace.Provider).Observe(rate)
		}
	}
}
