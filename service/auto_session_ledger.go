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
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

const (
	autoSessionLedgerNamespace = "new-api:autorouter:ledger:v1"
	autoSessionLedgerTTL       = 2 * time.Hour
)

// autoSessionLedgerRecord 是会话上一轮实际落地的路由与策略代存的 Memo，下一次真正选路时原样交给策略。
type autoSessionLedgerRecord struct {
	LastTurn     *autorouter.LastTurnLedger `json:"last_turn,omitempty"`
	StrategyMemo json.RawMessage            `json:"strategy_memo,omitempty"`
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

// resolveAutoSessionIdentity 提取会话串联标识：
// 1. 请求体显式 session_id / prompt_cache_key；
// 2. 会话亲和规则命中的 Header 或字段值；
// 3. 退回提示词首块哈希（覆盖无 session_id 的裸 SDK 对话）。
func resolveAutoSessionIdentity(c *gin.Context, body []byte, instruction autorouter.Instruction, prefix attemptlog.PrefixHashes) string {
	if id := autorouter.ExtractBodySessionKey(body); id != "" {
		return id
	}
	if instruction.Session != "" {
		return instruction.Session
	}
	if c != nil {
		if setting := operation_setting.GetChannelAffinitySetting(); setting != nil && setting.Enabled {
			usingGroup := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
			if match, ok := matchChannelAffinityRule(c, setting, autorouter.AutoModel, usingGroup); ok && match.affinityValue != "" {
				return match.affinityValue
			}
		}
		for _, header := range []string{"X-Session-Id", "X-Conversation-Id"} {
			if val := strings.TrimSpace(c.GetHeader(header)); val != "" {
				return val
			}
		}
	}
	if root := attemptlog.RootPrefixBlock(prefix.Prefix); root != "" {
		return root
	}
	return instruction.Text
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
	cache := getAutoSessionLedgerCache()
	if sessionID != "" {
		_ = cache.SetWithTTL(autoSessionLedgerKey(strategyID, "sess", tokenID, sessionID), rec, autoSessionLedgerTTL)
	}
	if instruction.Text != "" {
		_ = cache.SetWithTTL(autoSessionLedgerKey(strategyID, "inst", tokenID, instruction.Text), rec, autoSessionLedgerTTL)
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

// loadAutoSessionContext 读取指定策略隔离的会话账本，没有上一轮时返回 nil。
func loadAutoSessionContext(strategyID string, tokenID int, sessionID string, instruction autorouter.Instruction) *autorouter.SessionContext {
	rec, found := loadAutoSessionLedger(strategyID, tokenID, sessionID, instruction)
	if !found || rec.LastTurn == nil {
		return nil
	}
	lastTurn := *rec.LastTurn
	var memo json.RawMessage
	if len(rec.StrategyMemo) > 0 {
		memo = append(json.RawMessage(nil), rec.StrategyMemo...)
	}
	return &autorouter.SessionContext{LastTurn: &lastTurn, StrategyMemo: memo}
}
