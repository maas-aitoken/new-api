package autorouter

import "math"

// UsageBaseline 是模型过去 24 小时每分钟用量的 P95 基准。
type UsageBaseline struct {
	RPM float64
	TPM float64
}

// UsageCapacity 按当前 RPM/TPM 相对 24 小时 P95 基准的比例估算剩余容量：
// 容量 = 1 - min(1, max(当前 RPM/基准 RPM, 当前 TPM/基准 TPM))。
// 没有任何基准时容量按 1 处理，第二个返回值 false 表示容量未知。
func UsageCapacity(currentRPM, currentTPM float64, baseline UsageBaseline) (float64, bool) {
	peak := 0.0
	known := false
	if baseline.RPM > 0 {
		peak = max(peak, max(currentRPM, 0)/baseline.RPM)
		known = true
	}
	if baseline.TPM > 0 {
		peak = max(peak, max(currentTPM, 0)/baseline.TPM)
		known = true
	}
	if !known {
		return 1, false
	}
	if math.IsNaN(peak) || math.IsInf(peak, 0) {
		return 1, false
	}
	return clampCapacity(1 - min(peak, 1)), true
}

func clampCapacity(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 1
	}
	return min(max(value, 0), 1)
}
