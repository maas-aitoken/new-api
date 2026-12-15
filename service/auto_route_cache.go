package service

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

// 同轮复用：一条人类指令第一次真正选路后，网关记下策略给出的 Top-K，这条指令后续的请求
// （agent 循环里的工具轮）直接落地，不再调用策略。键都带策略 ID，主策略、兜底策略和实验各变体
// 互不读取；会话里刚失败过的模型不带策略 ID，它说的是上游模型，与哪个策略选中无关。
const (
	autoRouteCacheNamespace = "new-api:autorouter:route:v1"
	autoRouteCacheTTL       = 2 * time.Hour
	// autoFailedModelTTL 是请求在某个模型上失败后，同一会话的后续请求跳过它的时长。
	// 再次失败会续期；模型恢复后不久流量就会回来。
	autoFailedModelTTL = 10 * time.Minute
	// ginKeyAutoFailedModelsKey 是本次请求所属会话的失败模型缓存键；请求既没有会话也没有指令时为空。
	ginKeyAutoFailedModelsKey = "auto_failed_models_key"
)

// autoRouteCacheEntry 是网关替策略记下的一次选路，或一个会话刚失败过的模型。
type autoRouteCacheEntry struct {
	// Decisions 是策略给出、经网关校验过的 Top-K，第一项是落地的路由，其余是重试时依次顺延的备选。
	Decisions []autorouter.DecisionItem `json:"decisions,omitempty"`
	TaskType  string                    `json:"task_type,omitempty"`
	// Previous 是选路时的上一条指令。同一句话作为新一轮再发时上一条指令变了，不能复用。
	Previous string `json:"previous,omitempty"`
	// Reusable 是策略的声明。没有声明的路由照样记下，供子 Agent 继承，但同一指令的后续请求仍会调用策略。
	Reusable     bool     `json:"reusable,omitempty"`
	FailedModels []string `json:"failed_models,omitempty"`
}

var (
	autoRouteCacheOnce sync.Once
	autoRouteCache     *cachex.HybridCache[autoRouteCacheEntry]
)

func getAutoRouteCache() *cachex.HybridCache[autoRouteCacheEntry] {
	autoRouteCacheOnce.Do(func() {
		autoRouteCache = cachex.NewHybridCache[autoRouteCacheEntry](cachex.HybridCacheConfig[autoRouteCacheEntry]{
			Namespace: cachex.Namespace(autoRouteCacheNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.JSONCodec[autoRouteCacheEntry]{},
			Memory: func() *hot.HotCache[string, autoRouteCacheEntry] {
				return hot.NewHotCache[string, autoRouteCacheEntry](hot.LRU, 100_000).
					WithTTL(autoRouteCacheTTL).
					WithJanitor().
					Build()
			},
		})
	})
	return autoRouteCache
}

// autoRouteCacheKey 的种类：r 是一条指令的路由（策略、令牌、会话、指令），s 是会话最近的路由
// （策略、令牌、会话），f 是会话刚失败过的模型（令牌、会话，没有会话时用指令）。
func autoRouteCacheKey(kind string, tokenID int, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{strconv.Itoa(tokenID)}, parts...), "\x00")))
	return kind + ":" + hex.EncodeToString(sum[:])
}

// loadFailedModels 读出会话刚失败过的模型，作为本次请求的失败列表：复用和真正选路都跳过它们。
// 剔除后策略模型池里一个可服务的模型都不剩时忽略这份列表。
func (s *autoRouteSession) loadFailedModels(c *gin.Context, candidates AutoCandidates) {
	instruction := s.instruction
	if instruction.Session == "" && instruction.Text == "" {
		return
	}
	sessionless := ""
	if instruction.Session == "" {
		sessionless = instruction.Text
	}
	key := autoRouteCacheKey("f", common.GetContextKeyInt(c, constant.ContextKeyTokenId), instruction.Session, sessionless)
	c.Set(ginKeyAutoFailedModelsKey, key)
	entry, found, _ := getAutoRouteCache().Get(key)
	if !found || len(entry.FailedModels) == 0 {
		return
	}
	overridable := func(name string) bool { return candidates.Serves(name, true) }
	if slices.ContainsFunc(discoverStrategyModelPool(s.strategyCfg, candidates), func(model string) bool {
		return !slices.Contains(entry.FailedModels, model) && autorouter.ModelAvailable(model, overridable)
	}) {
		s.conversationFailed = entry.FailedModels
		c.Set(ginKeyAutoFailedModels, slices.Clone(entry.FailedModels))
	}
}

// reuseRoute 复用同轮路由：子 Agent 与上下文压缩沿用会话最近的路由，同一条指令的后续请求沿用
// 这条指令第一次选出的路由。落地的模型必须不在失败列表里、仍在策略模型池里、按它的推理处置方式
// 仍可服务，否则交给策略重新选路。
func (s *autoRouteSession) reuseRoute(c *gin.Context, candidates AutoCandidates) (*autorouter.Result, bool) {
	instruction := s.instruction
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	cache := getAutoRouteCache()
	var entry autoRouteCacheEntry
	trace := &autorouter.Trace{
		Request:      buildRequestTraceFromPayload(s.protocol, instruction, false),
		FailedModels: s.conversationFailed,
	}
	source := autorouter.SourceCache
	var found bool
	switch {
	case instruction.Compaction && instruction.Session != "", instruction.Text == "" && instruction.Session != "":
		entry, found, _ = cache.Get(autoRouteCacheKey("s", tokenID, s.effectiveStrategyID, instruction.Session))
		if !found {
			return nil, false
		}
		trace.Judgment = autorouter.JudgmentSession
		if instruction.Compaction {
			trace.Judgment = autorouter.JudgmentCompaction
		}
		source = autorouter.SourceInherit
	case instruction.Text != "":
		entry, found, _ = cache.Get(autoRouteCacheKey("r", tokenID, s.effectiveStrategyID, instruction.Session, instruction.Text))
		if !found || !entry.Reusable || entry.Previous != instruction.Previous {
			return nil, false
		}
		trace.Judgment = autorouter.JudgmentCache
	default:
		return nil, false
	}

	failed := failedAutoModels(c)
	pool := discoverStrategyModelPool(s.strategyCfg, candidates)
	usable := slices.DeleteFunc(slices.Clone(entry.Decisions), func(item autorouter.DecisionItem) bool {
		return slices.Contains(failed, item.Model) || !slices.Contains(pool, item.Model) || !autoDecisionServable(item, candidates)
	})
	if len(usable) == 0 || len(entry.Decisions) == 0 || usable[0].Model != entry.Decisions[0].Model {
		return nil, false
	}
	pref := autorouter_setting.GetAutoRouterSetting().EffectivePreference(common.GetContextKeyString(c, constant.ContextKeyTokenAutoPreference))
	res, ok := s.materializeDecision(c, usable[0], entry.TaskType, pref, 0, buildPickFromStrategyDecisions(usable), candidates)
	if !ok {
		return nil, false
	}
	res.Source = source
	trace.Ladder = []autorouter.LadderStep{{Profile: entry.TaskType, Outcome: autorouter.OutcomeInherited, Model: res.Model}}
	res.Trace = trace
	s.queuedDecisions = usable[1:]
	s.routeReusable = entry.Reusable
	c.Set(ginKeyAutoRouterResult, res)
	common.SetContextKey(c, constant.ContextKeyAutoRouted, true)
	if trace.Judgment == autorouter.JudgmentCache {
		// 每次复用都重写一遍：续期，并让这一刻派出的子 Agent 继承它。
		s.rememberRoute(c)
	}
	recordAutoSessionTurn(c)
	return res, true
}

// rememberRoute 记下本次请求当前落地的路由，写在实际给出它的策略名下：有指令时记为这条指令的路由，
// 有会话且不是父 Agent 派发的任务时记为会话最近的路由。上下文压缩不记。
func (s *autoRouteSession) rememberRoute(c *gin.Context) {
	instruction := s.instruction
	if instruction.Compaction || s.routeDecision.Model == "" {
		return
	}
	entry := autoRouteCacheEntry{
		Decisions: append([]autorouter.DecisionItem{s.routeDecision}, s.queuedDecisions...),
		TaskType:  s.routeTaskType,
		Previous:  instruction.Previous,
		Reusable:  s.routeReusable,
	}
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	cache := getAutoRouteCache()
	if instruction.Text != "" {
		_ = cache.SetWithTTL(autoRouteCacheKey("r", tokenID, s.effectiveStrategyID, instruction.Session, instruction.Text), entry, autoRouteCacheTTL)
	}
	if instruction.Session != "" && !instruction.Agent {
		_ = cache.SetWithTTL(autoRouteCacheKey("s", tokenID, s.effectiveStrategyID, instruction.Session), entry, autoRouteCacheTTL)
	}
}
