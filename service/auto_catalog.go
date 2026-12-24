package service

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/QuantumNous/new-api/tokenkit"
)

var (
	catalogTierCheckpoints = []int64{32_000, 128_000, 200_000, 500_000}
	lenThresholdPattern    = regexp.MustCompile(`\blen\s*(<=|<|>=|>)\s*(\d+)\b`)
)

func collectTierCheckpoints(expr string) []int64 {
	seen := make(map[int64]bool, len(catalogTierCheckpoints)+4)
	add := func(v int64) {
		if v > 0 {
			seen[v] = true
		}
	}
	for _, pt := range catalogTierCheckpoints {
		add(pt)
	}
	for _, m := range lenThresholdPattern.FindAllStringSubmatch(expr, -1) {
		n, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil || n <= 0 {
			continue
		}
		switch m[1] {
		case "<":
			add(n - 1)
			add(n)
		case "<=":
			add(n)
			add(n + 1)
		case ">":
			add(n)
			add(n + 1)
		case ">=":
			add(n - 1)
			add(n)
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// BuildAutoRouterCatalog 导出无敏感凭证的 Auto 选路聚合目录：
// 拆解后的模型基础价格、分组倍率、渠道费用倍率与优先级/权重、能力声明、实时容量余量、
// 近 1 小时性能统计与 10/30 分钟模型成功率、平均 TTFT。
func BuildAutoRouterCatalog() (*autorouter.CatalogSnapshot, error) {
	channels, err := model.GetAllChannels(0, 0, true, true)
	if err != nil {
		return nil, err
	}
	groupRatios := ratio_setting.GetGroupRatioCopy()
	groupNames := append(slices.Sorted(maps.Keys(groupRatios)), "auto")
	now := time.Now().Unix()
	perfByModel := queryCatalogPerf1h(now, groupNames)
	metrics10m := queryCatalogMetrics(10)
	metrics30m := queryCatalogMetrics(30)
	capacities := model.GetModelUsageCapacities()
	return buildAutoRouterCatalogSnapshot(channels, perfByModel, metrics10m, metrics30m, capacities)
}

// BuildAutoRouterCatalogFromChannels 与数据库解耦，便于单元测试验证脱敏规则与价格/容量聚合。
func BuildAutoRouterCatalogFromChannels(channels []*model.Channel) (*autorouter.CatalogSnapshot, error) {
	return buildAutoRouterCatalogSnapshot(channels, nil, nil, nil, nil)
}

func queryCatalogPerf1h(now int64, groupNames []string) map[string]*autorouter.CatalogPerfSummary {
	perfByModel := make(map[string]*autorouter.CatalogPerfSummary)
	rows, err := model.QueryRelayAttemptPerfBuckets(now-3600, now, 3600, groupNames, nil)
	if err != nil {
		common.SysError("failed to query model performance metrics: " + err.Error())
		return perfByModel
	}
	type aggregate struct {
		requests, successes, latencyMs, ttftMs, ttftCount, outputTokens, generationMs int64
	}
	byModel := make(map[string]*aggregate)
	for _, row := range rows {
		item := byModel[row.ModelName]
		if item == nil {
			item = &aggregate{}
			byModel[row.ModelName] = item
		}
		item.requests += row.RequestCount
		item.successes += row.SuccessCount
		item.latencyMs += row.TotalLatencyMs
		item.ttftMs += row.TtftSumMs
		item.ttftCount += row.TtftCount
		item.outputTokens += row.OutputTokens
		item.generationMs += row.GenerationMs
	}
	for modelName, item := range byModel {
		if item.requests <= 0 {
			continue
		}
		summary := &autorouter.CatalogPerfSummary{
			AvgLatencyMs: item.latencyMs / item.requests,
			SuccessRate:  math.Round(float64(item.successes)/float64(item.requests)*10000) / 100,
		}
		if item.ttftCount > 0 {
			summary.AvgTtftMs = item.ttftMs / item.ttftCount
		}
		if item.generationMs > 0 {
			summary.AvgTps = math.Round(float64(item.outputTokens)/(float64(item.generationMs)/1000)*100) / 100
		}
		perfByModel[modelName] = summary
	}
	return perfByModel
}

// queryCatalogMetrics 复用模型可用性看板的窗口统计，返回各模型的成功率与平均 TTFT。
func queryCatalogMetrics(minutes int) map[string]*autorouter.CatalogModelMetrics {
	result := make(map[string]*autorouter.CatalogModelMetrics)
	window, err := model.GetRecentModelAvailability(minutes, nil)
	if err != nil {
		common.SysError("failed to query model availability for auto catalog: " + err.Error())
		return result
	}
	for _, row := range window.Models {
		scored := row.SuccessCount + row.StreamErrorCount + row.FailedCount
		if scored <= 0 {
			continue
		}
		item := &autorouter.CatalogModelMetrics{
			SuccessRate: math.Round(float64(row.SuccessCount)/float64(scored)*10000) / 100,
			Samples:     scored,
		}
		if row.TtftCount > 0 {
			item.AvgTtftMs = row.TtftSumMs / row.TtftCount
			item.TtftSamples = row.TtftCount
		}
		result[row.ModelName] = item
	}
	return result
}

func buildAutoRouterCatalogSnapshot(
	channels []*model.Channel,
	perfByModel map[string]*autorouter.CatalogPerfSummary,
	metrics10m map[string]*autorouter.CatalogModelMetrics,
	metrics30m map[string]*autorouter.CatalogModelMetrics,
	capacities map[string]model.ModelCapacity,
) (*autorouter.CatalogSnapshot, error) {
	setting := autorouter_setting.GetAutoRouterSetting()
	groupRatios := ratio_setting.GetGroupRatioCopy()

	enabledChannels := make([]*model.Channel, 0, len(channels))
	for _, ch := range channels {
		if ch == nil || ch.Status != common.ChannelStatusEnabled {
			continue
		}
		enabledChannels = append(enabledChannels, ch)
	}

	// 汇总所有活跃模型名：包括启用渠道直接提供的模型、对应的无推理后缀基础名、以及各策略声明的候选模型。
	modelSet := make(map[string]bool)
	channelsByExactModel := make(map[string][]*model.Channel)
	for _, ch := range enabledChannels {
		for _, m := range ch.GetModels() {
			m = strings.TrimSpace(m)
			if m == "" || m == autorouter.AutoModel {
				continue
			}
			modelSet[m] = true
			channelsByExactModel[m] = append(channelsByExactModel[m], ch)
			if base := reasoning.BaseModelName(m); base != "" && base != m {
				modelSet[base] = true
			}
			if idx := strings.LastIndex(m, "-"); idx > 0 && slices.Contains(autorouter.Efforts(), m[idx+1:]) {
				modelSet[m[:idx]] = true
			}
		}
	}
	for _, cfg := range setting.Strategies {
		for _, m := range cfg.CandidateModels {
			m = strings.TrimSpace(m)
			if m != "" && m != autorouter.AutoModel {
				modelSet[m] = true
			}
		}
	}

	modelNames := slices.Sorted(maps.Keys(modelSet))

	modelsMap := make(map[string]autorouter.CatalogModel, len(modelNames))
	for _, modelName := range modelNames {
		pricing, priced := resolveCatalogModelPricing(modelName)
		servingChannels := collectCatalogChannels(modelName, channelsByExactModel, capacities)
		if !priced && len(servingChannels) == 0 {
			continue
		}

		var maxIn, maxOut *int64
		var declaredEfforts []string
		baseName := capabilityBaseModel(modelName)
		if spec, declared := model.ResolveModelCapability(baseName); declared {
			maxIn = spec.Context.MaxInputTokens
			maxOut = spec.Context.MaxOutputTokens
			if spec.Reasoning.Declared() && (spec.Reasoning.Supported == nil || *spec.Reasoning.Supported) {
				if len(spec.Reasoning.Efforts) > 0 {
					declaredEfforts = slices.Clone(spec.Reasoning.Efforts)
				} else {
					declaredEfforts = slices.DeleteFunc(autorouter.Efforts(), func(e string) bool {
						return spec.Reasoning.Mandatory != nil && *spec.Reasoning.Mandatory && e == "none"
					})
				}
			}
		}

		modelsMap[modelName] = autorouter.CatalogModel{
			TokenizerFamily: string(tokenkit.ModelFamily(modelName)),
			MaxInputTokens:  maxIn,
			MaxOutputTokens: maxOut,
			DeclaredEfforts: declaredEfforts,
			Pricing:         pricing,
			Channels:        servingChannels,
			Perf1h:          perfByModel[modelName],
			Metrics10m:      metrics10m[modelName],
			Metrics30m:      metrics30m[modelName],
		}
	}

	// 版本哈希只针对结构化配置（价格、分组倍率、渠道拓扑与倍率），排除实时变化的可用性指标，
	// 方便调用方对比静态配置是否变更。
	versionDigest := computeCatalogVersion(groupRatios, modelsMap)

	return &autorouter.CatalogSnapshot{
		Version:     versionDigest,
		GeneratedAt: time.Now().Unix(),
		GroupRatios: groupRatios,
		Models:      modelsMap,
	}, nil
}

func collectCatalogChannels(
	modelName string,
	channelsByExactModel map[string][]*model.Channel,
	capacities map[string]model.ModelCapacity,
) []autorouter.CatalogChannel {
	type agg struct {
		ch      *model.Channel
		serving string
		efforts []string
	}
	byID := make(map[int]*agg)

	for _, ch := range channelsByExactModel[modelName] {
		entry := &agg{ch: ch, serving: modelName}
		if eff, ok := model.EffectiveChannelCapability(ch.Id, capabilityBaseModel(modelName)); ok && eff.Reasoning.Declared() {
			if eff.Reasoning.Supported == nil || *eff.Reasoning.Supported {
				if len(eff.Reasoning.Efforts) > 0 {
					entry.efforts = slices.Clone(eff.Reasoning.Efforts)
				} else {
					entry.efforts = slices.DeleteFunc(autorouter.Efforts(), func(e string) bool {
						return eff.Reasoning.Mandatory != nil && *eff.Reasoning.Mandatory && e == "none"
					})
				}
			}
		}
		byID[ch.Id] = entry
	}
	// 兼容按后缀名（如 deepseek-r1-high）配置在渠道上的档位变体。
	for _, effort := range autorouter.Efforts() {
		variant := modelName + "-" + effort
		for _, ch := range channelsByExactModel[variant] {
			entry, exists := byID[ch.Id]
			if !exists {
				entry = &agg{ch: ch, serving: variant}
				byID[ch.Id] = entry
			}
			if !slices.Contains(entry.efforts, effort) {
				entry.efforts = append(entry.efforts, effort)
			}
		}
	}

	if len(byID) == 0 {
		return nil
	}
	ids := slices.Sorted(maps.Keys(byID))
	result := make([]autorouter.CatalogChannel, 0, len(ids))
	for _, id := range ids {
		item := byID[id]
		ch := item.ch
		settingRaw := ""
		if ch.Setting != nil {
			settingRaw = *ch.Setting
		}
		mult := model.ChannelCostMultiplier(settingRaw, model.CostMultiplierModel(ch.GetModels(), item.serving))
		if mult <= 0 {
			mult = 1
		}
		weight := ch.GetWeight()
		if weight <= 0 {
			weight = 1
		}
		var groups []string
		for g := range strings.SplitSeq(ch.Group, ",") {
			if g = strings.TrimSpace(g); g != "" {
				groups = append(groups, g)
			}
		}
		capScore := 1.0
		capKnown := false
		capRes, ok := capacities[item.serving]
		if !ok {
			capRes, ok = capacities[modelName]
		}
		if ok {
			capScore = capRes.Score
			capKnown = capRes.Known
		}
		result = append(result, autorouter.CatalogChannel{
			ChannelID:      ch.Id,
			Groups:         groups,
			Priority:       ch.GetPriority(),
			Weight:         weight,
			CostMultiplier: mult,
			Efforts:        item.efforts,
			CapacityScore:  capScore,
			CapacityKnown:  capKnown,
		})
	}
	return result
}

func resolveCatalogModelPricing(originModel string) (autorouter.CatalogModelPricing, bool) {
	billingName := ratio_setting.FormatMatchingModelName(originModel)
	if billingName == "" {
		billingName = originModel
	}
	if billing_setting.GetBillingMode(billingName) == billing_setting.BillingModeTieredExpr {
		return resolveCatalogTieredPricing(billingName)
	}
	if fixedPrice, fixed := ratio_setting.GetModelPrice(billingName, false); fixed {
		return autorouter.CatalogModelPricing{
			Kind:               autorouter.CatalogPricePerRequest,
			PerRequestPriceUSD: fixedPrice,
		}, true
	}
	ratio, configured, _ := ratio_setting.GetModelRatio(billingName)
	if !configured || common.QuotaPerUnit <= 0 {
		return autorouter.CatalogModelPricing{}, false
	}
	inPrice := ratio * 1_000_000 / common.QuotaPerUnit
	outPrice := inPrice * ratio_setting.GetCompletionRatio(billingName)
	cacheReadPrice := inPrice
	if cr, ok := ratio_setting.GetCacheRatio(billingName); ok && cr >= 0 {
		cacheReadPrice = inPrice * cr
	}
	cacheWritePrice := inPrice
	if cw, ok := ratio_setting.GetCreateCacheRatio(billingName); ok && cw > 0 {
		cacheWritePrice = inPrice * cw
	}
	return autorouter.CatalogModelPricing{
		Kind:                autorouter.CatalogPricePerToken,
		InputPricePerM:      inPrice,
		OutputPricePerM:     outPrice,
		CacheReadPricePerM:  cacheReadPrice,
		CacheWritePricePerM: cacheWritePrice,
	}, true
}

func resolveCatalogTieredPricing(billingName string) (autorouter.CatalogModelPricing, bool) {
	expr, ok := billing_setting.GetBillingExpr(billingName)
	if !ok || strings.TrimSpace(expr) == "" {
		return autorouter.CatalogModelPricing{}, false
	}
	hash := billingexpr.ExprHashString(expr)
	reqIn := billingexpr.RequestInput{}

	checkpoints := collectTierCheckpoints(expr)
	var tiers []autorouter.CatalogPriceTier
	for i, pt := range checkpoints {
		tokens := float64(pt)
		inCost, trace, err := billingexpr.RunExprByHashWithRequest(expr, hash,
			billingexpr.TokenParams{P: tokens, C: 0, Len: tokens}, reqIn)
		if err != nil {
			return autorouter.CatalogModelPricing{}, false
		}
		if trace.BillingUnit == billingexpr.BillingUnitRequest {
			fixed := 0.0
			if trace.FixedPrice != nil {
				fixed = *trace.FixedPrice
			}
			return autorouter.CatalogModelPricing{
				Kind:               autorouter.CatalogPricePerRequest,
				PerRequestPriceUSD: fixed,
			}, true
		}
		bothCost, _, err := billingexpr.RunExprByHashWithRequest(expr, hash,
			billingexpr.TokenParams{P: tokens, C: tokens, Len: tokens}, reqIn)
		if err != nil {
			return autorouter.CatalogModelPricing{}, false
		}
		crCost, _, crErr := billingexpr.RunExprByHashWithRequest(expr, hash,
			billingexpr.TokenParams{P: 0, CR: tokens, Len: tokens}, reqIn)
		inRate := inCost / tokens
		outRate := (bothCost - inCost) / tokens
		crRate := inRate
		if crErr == nil && crCost >= 0 && !math.IsNaN(crCost) {
			crRate = crCost / tokens
		}
		maxTok := pt
		if i == len(checkpoints)-1 {
			maxTok = 0
		}
		if len(tiers) > 0 {
			prev := tiers[len(tiers)-1]
			if math.Abs(prev.InputPricePerM-inRate) < 1e-9 &&
				math.Abs(prev.OutputPricePerM-outRate) < 1e-9 &&
				math.Abs(prev.CacheReadPricePerM-crRate) < 1e-9 {
				tiers[len(tiers)-1].MaxInputTokens = maxTok
				continue
			}
		}
		tiers = append(tiers, autorouter.CatalogPriceTier{
			MaxInputTokens:     maxTok,
			InputPricePerM:     inRate,
			OutputPricePerM:    outRate,
			CacheReadPricePerM: crRate,
		})
	}
	if len(tiers) == 0 {
		return autorouter.CatalogModelPricing{}, false
	}
	base := tiers[0]
	if len(tiers) == 1 {
		return autorouter.CatalogModelPricing{
			Kind:                autorouter.CatalogPricePerToken,
			InputPricePerM:      base.InputPricePerM,
			OutputPricePerM:     base.OutputPricePerM,
			CacheReadPricePerM:  base.CacheReadPricePerM,
			CacheWritePricePerM: base.InputPricePerM,
		}, true
	}
	return autorouter.CatalogModelPricing{
		Kind:                autorouter.CatalogPriceTiered,
		InputPricePerM:      base.InputPricePerM,
		OutputPricePerM:     base.OutputPricePerM,
		CacheReadPricePerM:  base.CacheReadPricePerM,
		CacheWritePricePerM: base.InputPricePerM,
		Tiers:               tiers,
	}, true
}

func computeCatalogVersion(
	groupRatios map[string]float64,
	models map[string]autorouter.CatalogModel,
) string {
	type staticChannel struct {
		ID             int      `json:"id"`
		Groups         []string `json:"g,omitempty"`
		Priority       int64    `json:"p"`
		Weight         int      `json:"w"`
		CostMultiplier float64  `json:"m"`
		Efforts        []string `json:"e,omitempty"`
	}
	type staticModel struct {
		Family          string                         `json:"f"`
		MaxIn           *int64                         `json:"in,omitempty"`
		MaxOut          *int64                         `json:"out,omitempty"`
		DeclaredEfforts []string                       `json:"de,omitempty"`
		Pricing         autorouter.CatalogModelPricing `json:"pr"`
		Channels        []staticChannel                `json:"ch,omitempty"`
	}
	staticMap := make(map[string]staticModel, len(models))
	for name, m := range models {
		chs := make([]staticChannel, 0, len(m.Channels))
		for _, c := range m.Channels {
			chs = append(chs, staticChannel{
				ID:             c.ChannelID,
				Groups:         c.Groups,
				Priority:       c.Priority,
				Weight:         c.Weight,
				CostMultiplier: c.CostMultiplier,
				Efforts:        c.Efforts,
			})
		}
		staticMap[name] = staticModel{
			Family:          m.TokenizerFamily,
			MaxIn:           m.MaxInputTokens,
			MaxOut:          m.MaxOutputTokens,
			DeclaredEfforts: m.DeclaredEfforts,
			Pricing:         m.Pricing,
			Channels:        chs,
		}
	}
	payload, _ := common.Marshal(struct {
		Groups map[string]float64     `json:"groups"`
		Models map[string]staticModel `json:"models"`
	}{
		Groups: groupRatios,
		Models: staticMap,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}
