package autorouter

// CatalogModelMetrics 是模型在一个可用性窗口内的成功率与平均首 token 延迟，
// 口径与数据看板的模型可用性表一致：调用方问题不计入成功率的分母，
// 平均 TTFT 只统计记到 TTFT 的尝试。Samples、TtftSamples 是对应的样本数，供策略判断样本是否足够。
type CatalogModelMetrics struct {
	SuccessRate float64 `json:"success_rate"`
	Samples     int64   `json:"samples"`
	AvgTtftMs   int64   `json:"avg_ttft_ms,omitempty"`
	TtftSamples int64   `json:"ttft_samples,omitempty"`
}
