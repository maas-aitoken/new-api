package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/attemptlog"
	"github.com/QuantumNous/new-api/pkg/autorouter"
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/autorouter_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

const (
	autoSessionLedgerNamespace = "new-api:autorouter:ledger:v1"
	// defaultHotPromptCacheTTLMs 是主流上游（Anthropic / OpenAI / DeepSeek）默认隐式或 ephemeral
	// KV-Cache 的存活窗口（5 分钟）。超过该间隔后，留守原模型通常不再享有热缓存折扣。
	defaultHotPromptCacheTTLMs = 5 * 60 * 1000
)

type autoSessionLedgerRecord struct {
	TurnCount               int                        `json:"turn_count"`
	LastInstruction         string                     `json:"last_instruction,omitempty"`
	SameInstructionStep     int                        `json:"same_instruction_step"`
	ConsecutiveTurnsOnModel int                        `json:"consecutive_turns_on_model"`
	ModelSwitchCount        int                        `json:"model_switch_count"`
	CumulativeCostUSD       float64                    `json:"cumulative_cost_usd"`
	LastTurn                *autorouter.LastTurnLedger `json:"last_turn,omitempty"`
	LastPrefix              attemptlog.PrefixHashes    `json:"last_prefix"`
	StrategyMemo            json.RawMessage            `json:"strategy_memo,omitempty"`
}

var (
	autoSessionLedgerOnce  sync.Once
	autoSessionLedgerCache *cachex.HybridCache[autoSessionLedgerRecord]
)

func getAutoSessionLedgerCache() *cachex.HybridCache[autoSessionLedgerRecord] {
	autoSessionLedgerOnce.Do(func() {
		autoSessionLedgerCache = cachex.NewHybridCache[autoSessionLedgerRecord](cachex.HybridCacheConfig[autoSessionLedgerRecord]{
			Namespace: cachex.Namespace(autoSessionLedgerNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.JSONCodec[autoSessionLedgerRecord]{},
			Memory: func() *hot.HotCache[string, autoSessionLedgerRecord] {
				return hot.NewHotCache[string, autoSessionLedgerRecord](hot.LRU, 50_000).
					WithTTL(2 * time.Hour).
					WithJanitor().
					Build()
			},
		})
	})
	return autoSessionLedgerCache
}

func autoSessionLedgerKey(strategyID, kind string, tokenID int, keyPart string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{strategyID, strconv.Itoa(tokenID), keyPart}, "\x00")))
	return kind + ":" + hex.EncodeToString(sum[:])
}

// resolveAutoSessionIdentity 提取会话串联标识及其来源：
// 1. 请求体显式 session_id / prompt_cache_key；
// 2. 会话亲和规则命中的 Header 或字段值；
// 3. 退回提示词首块哈希（覆盖无 session_id 的裸 SDK 对话）。
func resolveAutoSessionIdentity(c *gin.Context, body []byte, instruction autorouter.Instruction, prefix attemptlog.PrefixHashes) (sessionID, source string) {
	if id, src := autorouter.ExtractBodySessionKey(body); id != "" {
		return id, src
	}
	if instruction.Session != "" {
		return instruction.Session, autorouter.SessionSourceClientMetadata
	}
	if c != nil {
		if setting := operation_setting.GetChannelAffinitySetting(); setting != nil && setting.Enabled {
			usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
			if match, ok := matchChannelAffinityRule(c, setting, autorouter.AutoModel, usingGroup); ok && match.affinityValue != "" {
				return match.affinityValue, autorouter.SessionSourceAffinityHeader
			}
		}
		for _, header := range []string{"X-Session-Id", "X-Conversation-Id"} {
			if val := strings.TrimSpace(c.GetHeader(header)); val != "" {
				return val, autorouter.SessionSourceAffinityHeader
			}
		}
	}
	if root := attemptlog.RootPrefixBlock(prefix.Prefix); root != "" {
		return root, autorouter.SessionSourcePrefixChain
	}
	if instruction.Text != "" {
		return instruction.Text, autorouter.SessionSourceInstruction
	}
	return "", ""
}

func loadAutoSessionLedger(strategyID string, tokenID int, sessionID string, instruction autorouter.Instruction) (autoSessionLedgerRecord, bool) {
	cache := getAutoSessionLedgerCache()
	if sessionID != "" {
		if rec, found, _ := cache.Get(autoSessionLedgerKey(strategyID, "sess", tokenID, sessionID)); found {
			return rec, true
		}
	}
	// 无显式 session_id 且发生上下文压缩导致前缀首块变化时，按当前指令（同轮工具循环）或上一条指令串联。
	for _, instr := range []string{instruction.Text, instruction.Previous} {
		if instr == "" {
			continue
		}
		if rec, found, _ := cache.Get(autoSessionLedgerKey(strategyID, "inst", tokenID, instr)); found {
			return rec, true
		}
	}
	return autoSessionLedgerRecord{}, false
}

func saveAutoSessionLedger(strategyID string, tokenID int, sessionID string, instruction autorouter.Instruction, rec autoSessionLedgerRecord) {
	if instruction.Auxiliary {
		return
	}
	ttlSec := autorouter_setting.GetAutoRouterSetting().CacheTTLSeconds
	if ttlSec <= 0 {
		ttlSec = 7200
	}
	ttl := time.Duration(ttlSec) * time.Second
	cache := getAutoSessionLedgerCache()
	if sessionID != "" {
		_ = cache.SetWithTTL(autoSessionLedgerKey(strategyID, "sess", tokenID, sessionID), rec, ttl)
	}
	if instruction.Text != "" {
		_ = cache.SetWithTTL(autoSessionLedgerKey(strategyID, "inst", tokenID, instruction.Text), rec, ttl)
	}
}

func relayFormatFromAutoProtocol(protocol autorouter.Protocol) types.RelayFormat {
	switch protocol {
	case autorouter.ProtocolAnthropic:
		return types.RelayFormatClaude
	case autorouter.ProtocolResponses:
		return types.RelayFormatOpenAIResponses
	default:
		return types.RelayFormatOpenAI
	}
}

// buildSessionAndPrefixSignals 读取指定策略隔离的会话账本，计算跨轮前缀重合度与本次会话上下文。
func buildSessionAndPrefixSignals(
	strategyID string,
	tokenID int,
	sessionID string,
	instruction autorouter.Instruction,
	currPrefix attemptlog.PrefixHashes,
	totalPromptBytes int,
	nowMs int64,
) (*autorouter.SessionContext, *bool, *bool, int) {
	rec, found := loadAutoSessionLedger(strategyID, tokenID, sessionID, instruction)
	if !found || rec.LastTurn == nil {
		return nil, nil, nil, 0
	}

	lastTurn := *rec.LastTurn
	if lastTurn.CompletedAtMs > 0 && nowMs >= lastTurn.CompletedAtMs {
		lastTurn.ElapsedMs = nowMs - lastTurn.CompletedAtMs
	}
	sameStep := 1
	if instruction.Text != "" && instruction.Text == rec.LastInstruction {
		sameStep = rec.SameInstructionStep + 1
	}

	sysUnchanged := rec.LastPrefix.System == currPrefix.System
	toolsUnchanged := rec.LastPrefix.Tools == currPrefix.Tools
	matchedBytes := attemptlog.MatchedPrefixBytes(rec.LastPrefix.Prefix, currPrefix.Prefix, totalPromptBytes)

	var memo json.RawMessage
	if len(rec.StrategyMemo) > 0 {
		memo = append(json.RawMessage(nil), rec.StrategyMemo...)
	}

	ctx := &autorouter.SessionContext{
		TurnCount:               rec.TurnCount + 1,
		SameInstructionStep:     sameStep,
		ConsecutiveTurnsOnModel: rec.ConsecutiveTurnsOnModel,
		ModelSwitchCount:        rec.ModelSwitchCount,
		CumulativeCostUSD:       rec.CumulativeCostUSD,
		LastTurn:                &lastTurn,
		StrategyMemo:            memo,
	}
	return ctx, &sysUnchanged, &toolsUnchanged, matchedBytes
}

func isHotCacheReachable(
	candidateModel string,
	preselectedChannelID int,
	affinityChannelID int,
	sess *autorouter.SessionContext,
	sysUnchanged *bool,
	toolsUnchanged *bool,
) bool {
	if sess == nil || sess.LastTurn == nil {
		return false
	}
	last := sess.LastTurn
	if last.Model == "" || candidateModel != last.Model || last.ChannelID <= 0 {
		return false
	}
	if last.ElapsedMs < 0 || last.ElapsedMs > defaultHotPromptCacheTTLMs {
		return false
	}
	if sysUnchanged != nil && !*sysUnchanged {
		return false
	}
	if toolsUnchanged != nil && !*toolsUnchanged {
		return false
	}
	targetChannel := preselectedChannelID
	if targetChannel == 0 {
		targetChannel = affinityChannelID
	}
	return targetChannel > 0 && targetChannel == last.ChannelID
}
