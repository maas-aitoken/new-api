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

// AutoRouterListed 报告模型池 visible 里是否有 auto 能选的模型。内置兜底策略不额外限定候选模型，
// 外部策略都选不出时也由它选路，所以池子里只要有一个对话模型就可以列出 auto。
func AutoRouterListed(visible []string) bool {
	if !autorouter_setting.GetAutoRouterSetting().Enabled || slices.Contains(visible, autorouter.AutoModel) {
		return false
	}
	return slices.ContainsFunc(visible, func(m string) bool {
		m = strings.TrimSpace(m)
		return m != "" && !IsNonChatModel(m)
	})
}

// AutoRankedModel 返回请求模型在 15 分钟成功率统计中归属的基础模型名，供 /api/autorouter/catalog 导出。
// 内置兜底策略不限候选模型，所以每个模型都计入；策略显式登记的候选名（如 gpt-5.1-codex-max）按原名计，
// 不把看起来像档位的尾巴剥掉。
func AutoRankedModel(name string) string {
	setting := autorouter_setting.GetAutoRouterSetting()
	name = strings.TrimSpace(name)
	if !setting.Enabled || name == "" || name == autorouter.AutoModel {
		return ""
	}
	for _, cfg := range setting.Strategies {
		if slices.Contains(cfg.CandidateModels, name) {
			return name
		}
	}
	base := reasoning.BaseModelName(name)
	if base == "" {
		base = name
	}
	if idx := strings.LastIndex(base, "-"); idx > 0 && slices.Contains(autorouter.Efforts(), base[idx+1:]) {
		base = base[:idx]
	}
	return base
}

// AutoCandidates 由分发中间件提供，回答一个候选模型在当前令牌、分组、能力门控与定价下的可用性。
type AutoCandidates struct {
	Serves func(name string, ignoreClientReasoning bool) bool
	Why    func(name string) string
	// Shortfall explains a candidate Why rejects for capability, see CapabilityGate.ModelShortfall.
	Shortfall  func(name string) (undeclared bool, shortfalls []autorouter.Shortfall)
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
