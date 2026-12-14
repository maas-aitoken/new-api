package service

import (
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
)

const ginKeyAutoRouterResult = "autorouter_result"

var autoModelMetricsStore = newAutoModelMetrics()

func init() {
	autorouter.SetMetrics(autoModelMetricsStore)
}

// IsAutoRouterRequest reports whether the request asks the gateway to pick
// the model. Only conversational endpoints carry a human instruction to
// classify; elsewhere "auto" stays an ordinary, unknown model name.
func IsAutoRouterRequest(c *gin.Context, modelName string) bool {
	if modelName != autorouter.AutoModel || !autorouter_setting.GetAutoRouterSetting().Enabled {
		return false
	}
	_, supported := AutoRouterProtocol(c.Request.URL.Path)
	return supported
}

// AutoRouterProtocol 返回 auto 支持的入站协议，决定推理档位写进请求体的哪个字段；
// 其他路径 ok 为 false。
func AutoRouterProtocol(path string) (protocol autorouter.Protocol, ok bool) {
	switch mode := relayconstant.Path2RelayMode(path); {
	case strings.HasPrefix(path, "/v1/messages"):
		return autorouter.ProtocolAnthropic, true
	case mode == relayconstant.RelayModeResponses:
		return autorouter.ProtocolResponses, true
	case mode == relayconstant.RelayModeChatCompletions:
		return autorouter.ProtocolChat, true
	}
	return "", false
}

// AutoRouterListed 报告模型池 visible 是否包含可由已注册 Auto 策略选出的模型。
// 若存在未限制 candidate_models 的策略，任何非空模型池均可解析；若所有策略均限定了候选模型，
// 则要求至少一个候选基础模型（或其推理档位后缀变体）在 visible 中可用。
func AutoRouterListed(visible []string) bool {
	setting := autorouter_setting.GetAutoRouterSetting()
	if !setting.Enabled || len(setting.Strategies) == 0 || slices.Contains(visible, autorouter.AutoModel) {
		return false
	}
	hasAnyModel := slices.ContainsFunc(visible, func(m string) bool {
		m = strings.TrimSpace(m)
		return m != "" && m != autorouter.AutoModel
	})
	if !hasAnyModel {
		return false
	}
	isVisible := func(m string) bool { return slices.Contains(visible, m) }
	for _, cfg := range setting.Strategies {
		if len(cfg.CandidateModels) == 0 {
			return true
		}
		if slices.ContainsFunc(cfg.CandidateModels, func(m string) bool {
			return autorouter.ModelAvailable(strings.TrimSpace(m), isVisible)
		}) {
			return true
		}
	}
	return false
}

// AutoRankedModel 返回请求模型在 15 分钟成功率统计中归属的基础模型名，供 /api/autorouter/catalog 导出。
func AutoRankedModel(name string) string {
	setting := autorouter_setting.GetAutoRouterSetting()
	name = strings.TrimSpace(name)
	if !setting.Enabled || len(setting.Strategies) == 0 || name == "" || name == autorouter.AutoModel {
		return ""
	}
	base := reasoning.BaseModelName(name)
	if base == "" {
		base = name
	}
	if idx := strings.LastIndex(base, "-"); idx > 0 && slices.Contains(autorouter.Efforts(), base[idx+1:]) {
		base = base[:idx]
	}
	unrestricted := false
	for _, cfg := range setting.Strategies {
		if len(cfg.CandidateModels) == 0 {
			unrestricted = true
			continue
		}
		if slices.Contains(cfg.CandidateModels, name) {
			return name
		}
		if base != name && slices.Contains(cfg.CandidateModels, base) {
			return base
		}
	}
	if unrestricted {
		return base
	}
	return ""
}

// AutoCandidates 由分发中间件提供，回答一个候选模型在当前令牌、分组、能力门控与定价下的可用性。
type AutoCandidates struct {
	Serves     func(name string, ignoreClientReasoning bool) bool
	Why        func(name string) string
	Channels   func(name string) []int
	Price      func(name string) (price float64, ok bool)
	Costs      func(names []string, effort string, ignoreClientReasoning bool) (map[string]autorouter.Cost, *autorouter.PreviewOutcome)
	Metrics    func(models []string) map[string]autorouter.MetricSample
	AllModels  func() []string
	GroupRatio func(name string) float64
}

// ResolveAutoModel 通过可插拔策略分流中间件为 "auto" 请求选定模型与推理档位。
func ResolveAutoModel(c *gin.Context, candidates AutoCandidates) (*autorouter.Result, error) {
	return executePluggableAutoModel(c, candidates)
}

// AutoServingModel 返回选中基础模型后真正用于调度的模型名与推理写入方式。
func AutoServingModel(name, effort string, serves func(string) bool) (resolved string, effortInBody bool, ok bool) {
	if spec, declared := model.ResolveModelCapability(capabilityBaseModel(name)); declared && spec.Reasoning.Declared() && serves(name) {
		return name, true, true
	}
	resolved, ok = autorouter.ResolveVariant(name, effort, serves)
	return resolved, false, ok
}

// GetAutoRouterResult returns the routing outcome stored by ResolveAutoModel.
func GetAutoRouterResult(c *gin.Context) *autorouter.Result {
	value, ok := c.Get(ginKeyAutoRouterResult)
	if !ok {
		return nil
	}
	result, _ := value.(*autorouter.Result)
	return result
}
