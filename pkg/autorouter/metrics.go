package autorouter

import "time"

// MetricsWindow is how far back a MetricSample reaches.
const MetricsWindow = 15 * time.Minute

// MetricSample is a model's outcomes over MetricsWindow, aggregated across the gateway's
// instances. Successes and Failures count only outcomes attributable to the model.
// TtftSumMs and TtftCount add up the measured times to first content.
type MetricSample struct {
	Successes int64 `json:"successes"`
	Failures  int64 `json:"failures"`
	TtftSumMs int64 `json:"ttft_sum_ms,omitempty"`
	TtftCount int64 `json:"ttft_count,omitempty"`
}
