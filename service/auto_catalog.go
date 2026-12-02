package service

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	channelcapacity "github.com/QuantumNous/new-api/pkg/channel_capacity"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/QuantumNous/new-api/tokenkit"
)

var catalogTierCheckpoints = []int64{32_000, 128_000, 200_000, 500_000}

// BuildAutoRouterCatalog 导出无敏感凭证的 Auto 选路聚合目录：
// 拆解后的模型基础价格、分组倍率、渠道费用倍率与优先级/权重、能力声明、实时容量余量、
// 近 1 小时性能统计、5 分钟成败计数，以及可选的内置基准榜单。
func BuildAutoRouterCatalog(includeRanking bool) (*autorouter.CatalogSnapshot, error) {
	channels, err := model.GetAllChannels(0, 0, true, true)
	if err != nil {
		return nil, err
	}
	var pools []*model.CapacityPool
	if allPools, pErr := model.GetCapacityPools(""); pErr == nil {
		pools = allPools
	}
	groupRatios := ratio_setting.GetGroupRatioCopy()
	groupNames := append(slices.Sorted(maps.Keys(groupRatios)), "auto")
	perfByModel := queryCatalogPerf1h(groupNames)
	return buildAutoRouterCatalogSnapshot(channels, pools, perfByModel, includeRanking)
}

// BuildAutoRouterCatalogFromChannels 与数据库解耦，便于单元测试验证脱敏规则与价格/容量聚合。
func BuildAutoRouterCatalogFromChannels(channels []*model.Channel, includeRanking bool) (*autorouter.CatalogSnapshot, error) {
	return buildAutoRouterCatalogSnapshot(channels, nil, nil, includeRanking)
}

func queryCatalogPerf1h(groupNames []string) map[string]*autorouter.CatalogPerfSummary {
	perfByModel := make(map[string]*autorouter.CatalogPerfSummary)
	perfAll, perfErr := perfmetrics.QuerySummaryAll(1, groupNames)
	if perfErr != nil {
		return perfByModel
	}
	for _, item := range perfAll.Models {
		perfByModel[item.ModelName] = &autorouter.CatalogPerfSummary{
			AvgLatencyMs: item.AvgLatencyMs,
			AvgTps:       item.AvgTps,
			SuccessRate:  item.SuccessRate,
		}
		if detail, qErr := perfmetrics.Query(perfmetrics.QueryParams{
			Model:         item.ModelName,
			Hours:         1,
			AllowedGroups: groupNames,
		}); qErr == nil && len(detail.Series) > 0 {
			var sumTtft, countTtft int64
			for _, pt := range detail.Series {
				if pt.AvgTtftMs > 0 {
					sumTtft += pt.AvgTtftMs
					countTtft++
				}
			}
			if countTtft > 0 {
				perfByModel[item.ModelName].AvgTtftMs = sumTtft / countTtft
			}
		}
	}
	return perfByModel
}

func buildAutoRouterCatalogSnapshot(
	channels []*model.Channel,
	allPools []*model.CapacityPool,
	perfByModel map[string]*autorouter.CatalogPerfSummary,
	includeRanking bool,
) (*autorouter.CatalogSnapshot, error) {
	setting := autorouter_setting.GetAutoRouterSetting()
	ranking := setting.Ranking()
	groupRatios := ratio_setting.GetGroupRatioCopy()

	enabledChannels := make([]*model.Channel, 0, len(channels))
	for _, ch := range channels {
		if ch == nil || ch.Status != common.ChannelStatusEnabled {
			continue
		}
		enabledChannels = append(enabledChannels, ch)
	}

	// 汇总所有活跃模型名：包括启用渠道直接提供的模型、它们对应的无推理后缀基础名、以及榜单中的模型。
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
		}
	}
	for _, m := range ranking.DefaultModels {
		if m != "" {
			modelSet[m] = true
		}
	}
	for _, list := range ranking.TaskModels {
		for _, m := range list {
			if m != "" {
				modelSet[m] = true
			}
		}
	}

	modelNames := slices.Sorted(maps.Keys(modelSet))
	capacityLookup := buildCatalogCapacityLookup(enabledChannels, allPools)
	metrics5m := autoModelMetricsStore.Snapshot(modelNames)

	modelsMap := make(map[string]autorouter.CatalogModel, len(modelNames))
	for _, modelName := range modelNames {
		pricing, priced := resolveCatalogModelPricing(modelName)
		servingChannels := collectCatalogChannels(modelName, channelsByExactModel, capacityLookup)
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
			Metrics5m:       metrics5m[modelName],
		}
	}

	var catalogRanking *autorouter.CatalogRanking
	if includeRanking {
		catalogRanking = &autorouter.CatalogRanking{
			TaxonomyVersion: autorouter.TaxonomyVersion,
			DefaultModels:   slices.Clone(ranking.DefaultModels),
			TaskModels:      cloneStringSliceMap(ranking.TaskModels),
			TaskScores:      cloneNestedFloatMap(ranking.TaskScores),
		}
	}

	// 版本哈希只针对结构化配置（价格、分组倍率、渠道拓扑与倍率、榜单），排除每秒变化的 5m 计数器，
	// 方便调用方对比静态配置是否变更。
	versionDigest := computeCatalogVersion(groupRatios, modelsMap, catalogRanking)

	return &autorouter.CatalogSnapshot{
		Version:        versionDigest,
		GeneratedAt:    time.Now().Unix(),
		GroupRatios:    groupRatios,
		Models:         modelsMap,
		BuiltinRanking: catalogRanking,
	}, nil
}

type channelModelKey struct {
	channelID int
	serving   string
}

type channelCapacityResult struct {
	score float64
	known bool
}

func buildCatalogCapacityLookup(channels []*model.Channel, allPools []*model.CapacityPool) map[channelModelKey]channelCapacityResult {
	out := make(map[channelModelKey]channelCapacityResult)
	if len(channels) == 0 {
		return out
	}

	var poolMap map[int]*model.CapacityPool
	var poolViews map[int]CapacityPoolLimitView
	if len(allPools) > 0 {
		poolMap = make(map[int]*model.CapacityPool, len(allPools))
		for _, p := range allPools {
			poolMap[p.Id] = p
		}
		poolViews, _ = ResolveCapacityPoolLimits(allPools)
	}

	type refEntry struct {
		key       channelModelKey
		bucketKey string
		limit     dto.ModelLimit
		exhausted bool
	}
	var refs []refEntry
	bucketSet := make(map[string]bool)

	for _, ch := range channels {
		settingRaw := ""
		if ch.Setting != nil {
			settingRaw = *ch.Setting
		}
		mapping := ch.GetModelMapping()
		chModels := ch.GetModels()
		for _, m := range chModels {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			capModel := model.ChannelCapacityModel(chModels, mapping, m)
			capCfg := model.ChannelModelCapacityOf(settingRaw, mapping, capModel)
			bKey := channelcapacity.PoolID(ch.Id, capCfg.UpstreamModel)
			limit := capCfg.Limit
			exhausted := false
			if poolMap != nil && capCfg.CapacityPoolId > 0 {
				if _, bound := poolMap[capCfg.CapacityPoolId]; bound {
					bKey = channelcapacity.CapacityPoolID(capCfg.CapacityPoolId)
					view := poolViews[capCfg.CapacityPoolId]
					limit, exhausted = view.Limit, view.Exhausted
				}
			}
			if limit.IsZero() && !exhausted {
				continue
			}
			bucketSet[bKey] = true
			refs = append(refs, refEntry{
				key:       channelModelKey{channelID: ch.Id, serving: m},
				bucketKey: bKey,
				limit:     limit,
				exhausted: exhausted,
			})
		}
	}

	if len(bucketSet) == 0 {
		return out
	}
	usages, err := channelcapacity.Snapshot(slices.Sorted(maps.Keys(bucketSet)))
	if err != nil {
		return out
	}
	for _, r := range refs {
		usage := usages[r.bucketKey]
		score := autorouter.AggregateCapacity([]autorouter.CapacitySample{{
			Share:            1,
			RPMLimit:         float64(r.limit.RPM),
			RPMUsed:          float64(usage.RPM),
			TPMLimit:         float64(r.limit.TPM),
			TPMUsed:          float64(usage.TPM),
			ConcurrencyLimit: float64(r.limit.MaxConcurrency),
			ConcurrencyUsed:  float64(usage.InFlight),
			Exhausted:        r.exhausted,
		}})
		out[r.key] = channelCapacityResult{score: score, known: true}
	}
	return out
}

func collectCatalogChannels(
	modelName string,
	channelsByExactModel map[string][]*model.Channel,
	capacityLookup map[channelModelKey]channelCapacityResult,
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
		capRes, hasCap := capacityLookup[channelModelKey{channelID: ch.Id, serving: item.serving}]
		capScore := 1.0
		if hasCap {
			capScore = capRes.score
		}
		result = append(result, autorouter.CatalogChannel{
			ChannelID:      ch.Id,
			Groups:         groups,
			Priority:       ch.GetPriority(),
			Weight:         weight,
			CostMultiplier: mult,
			Efforts:        item.efforts,
			CapacityScore:  capScore,
			CapacityKnown:  hasCap,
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

	var tiers []autorouter.CatalogPriceTier
	for i, pt := range catalogTierCheckpoints {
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
		if i == len(catalogTierCheckpoints)-1 {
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
	ranking *autorouter.CatalogRanking,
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
		Groups  map[string]float64         `json:"groups"`
		Models  map[string]staticModel     `json:"models"`
		Ranking *autorouter.CatalogRanking `json:"ranking,omitempty"`
	}{
		Groups:  groupRatios,
		Models:  staticMap,
		Ranking: ranking,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}

func cloneStringSliceMap(src map[string][]string) map[string][]string {
	if src == nil {
		return nil
	}
	dst := make(map[string][]string, len(src))
	for k, v := range src {
		dst[k] = slices.Clone(v)
	}
	return dst
}

func cloneNestedFloatMap(src map[string]map[string]float64) map[string]map[string]float64 {
	if src == nil {
		return nil
	}
	dst := make(map[string]map[string]float64, len(src))
	for k, v := range src {
		dst[k] = maps.Clone(v)
	}
	return dst
}
