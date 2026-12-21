package standalone

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"autorouterd/autorouter"
	"autorouterd/internal/jsonx"
)

func secondsDuration(sec int) time.Duration { return time.Duration(sec) * time.Second }
func millisDuration(ms int) time.Duration   { return time.Duration(ms) * time.Millisecond }

const (
	defaultTopKDecisions    = 5
	defaultCatalogInterval  = 15 * time.Second
	defaultDecisionCacheMax = 16384
	defaultFailureCacheTTL  = 60 * time.Second
	maxInboundRequestBytes  = 4 * 1024 * 1024
)

// Config 配置独立运行的标准 Auto 选路服务。
// 该服务不直连网关数据库或 Redis，仅通过定时拉取 GET /api/autorouter/catalog
// 与对外暴露无状态 POST /v1/route（V2.1 协议）工作。
type Config struct {
	ListenAddr      string
	GatewayBaseURL  string
	CatalogToken    string
	CatalogInterval time.Duration

	ServerAPIKey string

	JevEndpoint string
	JevModel    string
	JevAPIKey   string
	JevTimeout  time.Duration

	MaxRunes               int
	PreviousMaxRunes       int
	DecisionCacheTTL       time.Duration
	DifficultyEfforts      []string
	DefaultEffort          string
	UpgradeBenefit         float64
	ContinuationTaskChange float64
	PreferenceWeights      autorouter.PreferenceWeights
	Ranking                *Ranking
	TopK                   int
	// FeedbackSampleRate 控制对满足条件的请求按概率要求网关插入效果反馈链接（0 关闭，1 全量，默认 0）。
	FeedbackSampleRate float64

	HTTPClient *http.Client
	// Logger 接收每个请求的选路摘要和 jev 失败，默认是写 stdout 的 JSON 日志。
	Logger *slog.Logger
}

func (c *Config) normalize() {
	if strings.TrimSpace(c.ListenAddr) == "" {
		c.ListenAddr = ":8310"
	}
	if c.CatalogInterval <= 0 {
		c.CatalogInterval = defaultCatalogInterval
	}
	if c.JevTimeout <= 0 {
		c.JevTimeout = 4 * time.Second
	}
	if c.MaxRunes <= 0 {
		c.MaxRunes = 2000
	}
	if c.PreviousMaxRunes <= 0 {
		c.PreviousMaxRunes = 500
	}
	if c.DecisionCacheTTL <= 0 {
		c.DecisionCacheTTL = 2 * time.Hour
	}
	if len(c.DifficultyEfforts) == 0 {
		c.DifficultyEfforts = []string{"low", "medium", "high", "xhigh"}
	}
	if c.DefaultEffort == "" {
		c.DefaultEffort = "medium"
	}
	if c.UpgradeBenefit <= 0 {
		c.UpgradeBenefit = 0.5
	}
	if c.ContinuationTaskChange <= 0 {
		c.ContinuationTaskChange = 0.5
	}
	if len(c.PreferenceWeights) == 0 {
		c.PreferenceWeights = maps.Clone(DefaultPreferenceWeights)
	}
	if c.Ranking == nil {
		shipped := ShippedRanking()
		c.Ranking = &shipped
	}
	if c.TopK <= 0 {
		c.TopK = defaultTopKDecisions
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
	}
}

type cachedDecisionEntry struct {
	decision  *autorouter.Decision
	failed    bool
	expiresAt time.Time
}

// standaloneMemo 借由网关提供的 session_context.strategy_memo（≤2KB）记下上一轮的路由
// 和是否拿到过判断，供子 Agent、上下文压缩和下一条指令沿用，自身无需额外部署外部存储。
// 同一条指令后续请求的复用由网关按响应里的 reusable 负责。
type standaloneMemo struct {
	Route      autorouter.Route `json:"r"`
	Classified bool             `json:"cl,omitempty"`
}

// Service 是遵循 V2.1 协议的独立内置选路服务实现。
type Service struct {
	cfg Config
	// build 和 config 是构建号与配置指纹，写进每条选路留痕。
	build         string
	config        string
	catalog       atomic.Pointer[autorouter.CatalogSnapshot]
	catalogSynced atomic.Bool
	lastSyncAt    atomic.Int64
	lastSyncErr   atomic.Pointer[string]

	cacheMu       sync.Mutex
	decisionCache map[string]cachedDecisionEntry
}

// HealthStatus 描述服务存活、Catalog 同步状态与最近一次同步诊断。
type HealthStatus struct {
	OK             bool   `json:"ok"`
	CatalogSynced  bool   `json:"catalog_synced"`
	CatalogVersion string `json:"catalog_version"`
	ModelsCount    int    `json:"models_count"`
	LastSyncAt     int64  `json:"last_sync_at,omitempty"`
	LastSyncError  string `json:"last_sync_error,omitempty"`
}

// NewService 创建独立选路服务实例，内置打包的基准榜单作冷启动兜底。
func NewService(cfg Config) *Service {
	cfg.normalize()
	return &Service{
		cfg:           cfg,
		build:         buildRevision(),
		config:        configFingerprint(cfg),
		decisionCache: make(map[string]cachedDecisionEntry),
	}
}

// Version 返回构建号和配置指纹，与选路留痕里的 build、config 一致。
func (s *Service) Version() (build, config string) {
	return s.build, s.config
}

// SyncCatalogOnce 从网关拉取最新聚合目录快照并原子更新内存视图。
func (s *Service) SyncCatalogOnce(ctx context.Context) error {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.GatewayBaseURL), "/")
	if base == "" {
		return nil
	}
	recordSyncErr := func(err error) error {
		msg := err.Error()
		s.lastSyncErr.Store(&msg)
		return err
	}
	targetURL := base + "/api/autorouter/catalog"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return recordSyncErr(err)
	}
	if tok := strings.TrimSpace(s.cfg.CatalogToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return recordSyncErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return recordSyncErr(fmt.Errorf("catalog sync %s returned HTTP %d", targetURL, resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return recordSyncErr(err)
	}
	var snap autorouter.CatalogSnapshot
	if err := jsonx.Unmarshal(body, &snap); err != nil {
		return recordSyncErr(err)
	}
	prevVer := catalogVersionOf(s.catalog.Load())
	hadErr := s.lastSyncErr.Swap(nil) != nil
	firstSync := !s.catalogSynced.Swap(true)
	s.catalog.Store(&snap)
	s.lastSyncAt.Store(time.Now().Unix())
	if firstSync || prevVer != snap.Version || hadErr {
		log.Printf("autorouterd: catalog synced (version=%s, models=%d)", snap.Version, len(snap.Models))
	}
	return nil
}

// StartCatalogSync 启动后台定时拉取协程，随 ctx 取消退出。
func (s *Service) StartCatalogSync(ctx context.Context) {
	if strings.TrimSpace(s.cfg.GatewayBaseURL) == "" {
		return
	}
	if err := s.SyncCatalogOnce(ctx); err != nil {
		log.Printf("autorouterd: initial catalog sync failed: %v", err)
	}
	go func() {
		ticker := time.NewTicker(s.cfg.CatalogInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				syncCtx, cancel := context.WithTimeout(ctx, min(s.cfg.CatalogInterval, 10*time.Second))
				if err := s.SyncCatalogOnce(syncCtx); err != nil {
					log.Printf("autorouterd: periodic catalog sync failed: %v", err)
				}
				cancel()
			}
		}
	}()
}

func (s *Service) healthSnapshot(ok bool) HealthStatus {
	snap := s.catalog.Load()
	out := HealthStatus{
		OK:            ok,
		CatalogSynced: s.catalogSynced.Load(),
		LastSyncAt:    s.lastSyncAt.Load(),
	}
	if snap != nil {
		out.CatalogVersion = snap.Version
		out.ModelsCount = len(snap.Models)
	}
	if errPtr := s.lastSyncErr.Load(); errPtr != nil {
		out.LastSyncError = *errPtr
	}
	return out
}

// Handler 返回标准 HTTP 路由处理器（GET /healthz、GET /readyz、POST /v1/route 与 POST /v1/feedback）。
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		raw, _ := jsonx.Marshal(s.healthSnapshot(true))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		ready := strings.TrimSpace(s.cfg.GatewayBaseURL) == "" || s.catalogSynced.Load()
		status := http.StatusOK
		if !ready {
			status = http.StatusServiceUnavailable
		}
		raw, _ := jsonx.Marshal(s.healthSnapshot(ready))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("/v1/route", s.handleRouteHTTP)
	mux.HandleFunc("/v1/feedback", s.handleFeedbackHTTP)
	return mux
}

func (s *Service) authorizeRequest(r *http.Request) bool {
	expected := strings.TrimSpace(s.cfg.ServerAPIKey)
	if expected == "" {
		return true
	}
	provided, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	provided = strings.TrimSpace(provided)
	expSum := sha256.Sum256([]byte(expected))
	prvSum := sha256.Sum256([]byte(provided))
	return ok && provided != "" && subtle.ConstantTimeCompare(prvSum[:], expSum[:]) == 1
}

func (s *Service) handleRouteHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !s.authorizeRequest(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxInboundRequestBytes))
	if err != nil {
		http.Error(w, `{"error":"failed to read request"}`, http.StatusBadRequest)
		return
	}
	var req autorouter.RouteRequest
	if err := jsonx.Unmarshal(body, &req); err != nil {
		http.Error(w, `{"error":"invalid JSON request"}`, http.StatusBadRequest)
		return
	}
	// v2.2 协议仅通过 X-Request-Id 请求头传递 request_id，body 中省略时从请求头回填，保证 trace 与日志同源。
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = strings.TrimSpace(r.Header.Get("X-Request-Id"))
	}
	resp := s.Route(r.Context(), &req)
	encoded, err := jsonx.Marshal(resp)
	if err != nil {
		http.Error(w, `{"error":"failed to encode response"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

func (s *Service) handleFeedbackHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	if !s.authorizeRequest(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxInboundRequestBytes))
	if err != nil {
		http.Error(w, `{"error":"failed to read request"}`, http.StatusBadRequest)
		return
	}
	var payload autorouter.FeedbackWebhookPayload
	if err := jsonx.Unmarshal(body, &payload); err != nil {
		http.Error(w, `{"error":"invalid JSON request"}`, http.StatusBadRequest)
		return
	}
	if payload.RouteRequestID == "" {
		payload.RouteRequestID = strings.TrimSpace(r.Header.Get("X-Request-Id"))
	}
	s.cfg.Logger.Info("auto feedback received",
		"route_request_id", payload.RouteRequestID,
		"answer_request_id", payload.AnswerRequestID,
		"strategy_id", payload.StrategyID,
		"experiment_id", payload.ExperimentID,
		"variant", payload.Variant,
		"token_id", payload.TokenID,
		"model", payload.Model,
		"effort", payload.Effort,
		"task_type", payload.TaskType,
		"rating", payload.Rating,
		"tags", payload.Tags,
		"comment", payload.Comment,
		"meta", string(payload.Meta),
		"submitted_at", payload.SubmittedAt,
	)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (s *Service) shouldRequestFeedback(req *autorouter.RouteRequest) bool {
	if req == nil || !req.Caller.FeedbackEligible || s.cfg.FeedbackSampleRate <= 0 {
		return false
	}
	if s.cfg.FeedbackSampleRate >= 1 {
		return true
	}
	return rand.Float64() < s.cfg.FeedbackSampleRate
}

// Route 基于 V2.1 请求与本地同步的 Catalog 快照执行完整内置选路算法。
func (s *Service) Route(ctx context.Context, req *autorouter.RouteRequest) autorouter.RouteResponse {
	if len(req.Candidates) == 0 {
		return autorouter.RouteResponse{}
	}
	routeStarted := time.Now()
	snap := s.catalog.Load()
	byModel := make(map[string]autorouter.CandidateRouteInfo, len(req.Candidates))
	for _, c := range req.Candidates {
		byModel[c.Model] = c
	}

	// 每条路由都由本服务写推理档位，客户端自己的推理字段会被改写，所以只看模型是否在候选里。
	servable := func(name string) bool {
		_, ok := byModel[name]
		return ok
	}

	policy := s.buildPolicy(req.Caller.AutoPreference, snap)
	routing := s.buildRoutingCandidates(req, snap, byModel, servable)

	var memo standaloneMemo
	var hasMemo bool
	if req.SessionContext != nil && len(req.SessionContext.StrategyMemo) > 0 {
		if jsonx.Unmarshal(req.SessionContext.StrategyMemo, &memo) == nil && memo.Route.Model != "" {
			hasMemo = true
		}
	}

	var previous *autorouter.Route
	var previousRecord *previousTrace
	previousClassified := false
	if req.SessionContext != nil && req.SessionContext.LastTurn != nil && req.SessionContext.LastTurn.Model != "" {
		lt := req.SessionContext.LastTurn
		previous = &autorouter.Route{
			Profile: lt.TaskType,
			Model:   lt.Model,
			Effort:  lt.Effort,
		}
		previousClassified = lt.Classified
		// 账本的 task_type 是上报的判断，unknown 也照报，网关见非空就记成已分类；
		// 画像和是否分类以本服务自己的 memo 为准，没有 memo 时 unknown 按未分类处理。
		switch {
		case hasMemo:
			previous.Profile = memo.Route.Profile
			previousClassified = memo.Classified
		case lt.TaskType == autorouter.TaskTypeUnknown:
			previous.Profile = ""
			previousClassified = false
		}
		previousRecord = &previousTrace{Route: *previous, Classified: previousClassified, From: "last_turn"}
	} else if hasMemo {
		r := memo.Route
		previous = &r
		previousClassified = memo.Classified
		previousRecord = &previousTrace{Route: r, Classified: previousClassified, From: "memo"}
	}

	trace := autorouter.Trace{Request: autorouter.RequestTrace{
		Session:       req.Instruction.SessionID != "",
		TextRunes:     utf8.RuneCountInString(req.Instruction.Text),
		PreviousRunes: utf8.RuneCountInString(req.Instruction.Previous),
	}}
	var jevRecord *jevTrace

	var route autorouter.Route
	var pick *autorouter.Pick
	var decision *autorouter.Decision
	classified := false
	reusable := false
	ok := false
	source := autorouter.SourceDefault
	judgment := autorouter.JudgmentNoInstruction
	var jevLatencyMs int64

	switch {
	case req.Instruction.IsCompaction:
		judgment = autorouter.JudgmentCompaction
		if previous != nil {
			if servable(previous.Model) {
				route = *previous
				source = autorouter.SourceInherit
				ok = true
				trace.Ladder = append(trace.Ladder, autorouter.LadderStep{Profile: previous.Profile, Outcome: autorouter.OutcomeInherited, Model: previous.Model})
			}
		}

	case req.Instruction.Text == "" && req.Instruction.SessionID != "":
		judgment = autorouter.JudgmentSession
		if previous != nil {
			if servable(previous.Model) {
				route = *previous
				source = autorouter.SourceInherit
				ok = true
				trace.Ladder = append(trace.Ladder, autorouter.LadderStep{Profile: previous.Profile, Outcome: autorouter.OutcomeInherited, Model: previous.Model})
			}
		}

	case req.Instruction.Text != "":
		state := autorouter.BuildState(req.Instruction.Text, req.Instruction.Previous, s.cfg.MaxRunes, s.cfg.PreviousMaxRunes)
		trace.Request.Truncated = state["current_task"] != req.Instruction.Text || state["previous_task"] != req.Instruction.Previous
		dKey := decisionCacheKey(req.Caller.TokenID, state["current_task"], state["previous_task"])
		var fromCache bool
		if cached, hit := s.getCachedDecision(dKey); hit {
			decision = cached.decision
			fromCache = cached.decision != nil
			judgment = autorouter.JudgmentCache
			if cached.failed {
				judgment = autorouter.JudgmentRecentFailure
			}
		} else if strings.TrimSpace(s.cfg.JevEndpoint) != "" {
			timeout := s.cfg.JevTimeout
			if req.Experiment.TimeoutBudgetMs > 150 {
				budget := time.Duration(req.Experiment.TimeoutBudgetMs-100) * time.Millisecond
				timeout = min(timeout, budget)
			}
			jevCtx, cancel := context.WithTimeout(ctx, timeout)
			started := time.Now()
			client := autorouter.JevClient{
				Endpoint:   s.cfg.JevEndpoint,
				Model:      s.cfg.JevModel,
				APIKey:     s.cfg.JevAPIKey,
				HTTPClient: s.cfg.HTTPClient,
			}
			jevResp, err := client.Classify(jevCtx, state)
			cancel()
			jevLatencyMs = time.Since(started).Milliseconds()
			jevRecord = &jevTrace{Model: s.cfg.JevModel}
			if err != nil {
				judgment = autorouter.JudgmentLiveFailed
				jevRecord.Error = jevErrorSummary(err)
				s.cfg.Logger.Warn("jev classify failed",
					"request_id", req.RequestID,
					"latency_ms", jevLatencyMs,
					"error", jevRecord.Error,
					"retry_after_s", int(defaultFailureCacheTTL.Seconds()))
				s.setCachedDecision(dKey, cachedDecisionEntry{failed: true, expiresAt: time.Now().Add(defaultFailureCacheTTL)})
			} else {
				judgment = autorouter.JudgmentLive
				if jevResp.Model != "" {
					jevRecord.Model = jevResp.Model
				}
				jevRecord.ServerMs = jevResp.LatencyMs
				decided := jevResp.Decision(req.Instruction.Previous != "")
				decision = &decided
				s.setCachedDecision(dKey, cachedDecisionEntry{decision: decision, expiresAt: time.Now().Add(s.cfg.DecisionCacheTTL)})
			}
		} else {
			judgment = autorouter.JudgmentLiveFailed
			jevRecord = &jevTrace{Error: "jev endpoint is not configured"}
		}

		effPrev := previous
		dislikedPrevious := req.SessionContext != nil && req.SessionContext.LastTurn != nil && req.SessionContext.LastTurn.UserRating < 0
		if effPrev != nil && (dislikedPrevious || (!previousClassified && decision.Classified())) {
			effPrev = nil
			previousRecord.Ignored = true
		}
		var inherited bool
		route, inherited, ok, pick = autorouter.SelectRoute(decision, effPrev, policy, routing, &trace)
		switch {
		case !inherited && fromCache:
			source = autorouter.SourceCache
		case !inherited:
			source = autorouter.SourceJev
		case effPrev != nil && route == *effPrev:
			source = autorouter.SourceInherit
		}
		classified = decision.Classified() || (previousClassified && effPrev != nil && route.Model == effPrev.Model)
		// 拿到了判断的路由可在同一条指令的后续请求里复用；jev 失败时的兜底路由不复用，
		// 下一轮还会来问，jev 恢复后就能重新分类。
		reusable = ok && decision != nil
	}

	if !ok {
		// 兜底另记一份留痕，只并入它试过的榜单，不覆盖上面对判断的有效性检查。
		var fallback autorouter.Trace
		route, _, ok, pick = autorouter.SelectRoute(nil, nil, policy, routing, &fallback)
		trace.Ladder = append(trace.Ladder, fallback.Ladder...)
		source = autorouter.SourceDefault
	}
	fallbackKind := ""
	if !ok {
		// 榜单中的模型全不在该令牌候选池里时，退回网关给的第一个可行候选模型。
		first := req.Candidates[0]
		route = autorouter.Route{Model: first.Model, Effort: s.cfg.DefaultEffort}
		source = autorouter.SourceDefault
		fallbackKind = fallbackFirstCandidate
		// ExplainUnroutable 假定没有一个榜单模型能服务。有任务榜单里的模型能服务、只是没判断时
		// 轮不到它，默认榜单那一步的跳过列表已经说明原因。
		if !policy.AnyModelAvailable(servable) {
			trace.Unroutable = policy.ExplainUnroutable(routing.Why)
		}
	}

	// 推理档位都由本服务定：判断按难度给出，沿用上一轮用上一轮写入的档位，其余用默认档位。
	if route.Effort == "" {
		route.Effort = s.cfg.DefaultEffort
	}
	effortMode := autorouter.EffortModeSet
	effortVal := route.Effort

	decisions := make([]autorouter.DecisionItem, 0, s.cfg.TopK)
	var topScore *float64
	if pick != nil && len(pick.Band) > 0 {
		val := pick.Band[0].Utility
		topScore = &val
	}
	decisions = append(decisions, autorouter.DecisionItem{
		Model:      route.Model,
		EffortMode: effortMode,
		Effort:     effortVal,
		Score:      topScore,
		Reason:     source,
	})

	// 将效用对比表中的后续高分候选一并附在 Top-K 队列，供网关上游失败时 0ms 内存顺延；
	// 子 Agent、上下文压缩或延续上一轮（pick 为 nil）时，按当前画像榜单与默认榜单补足备选模型。
	addedModels := map[string]bool{route.Model: true}
	if pick != nil {
		for _, cand := range pick.Band {
			if len(decisions) >= s.cfg.TopK {
				break
			}
			if addedModels[cand.Model] {
				continue
			}
			addedModels[cand.Model] = true
			scoreCopy := cand.Utility
			decisions = append(decisions, autorouter.DecisionItem{
				Model:      cand.Model,
				EffortMode: effortMode,
				Effort:     effortVal,
				Score:      &scoreCopy,
				Reason:     "utility_runner_up",
			})
		}
	}
	if len(decisions) < s.cfg.TopK {
		var backupLists [][]string
		if route.Profile != "" {
			backupLists = append(backupLists, policy.TaskModels[route.Profile])
			if cls := autorouter.TaskClass(route.Profile); cls != "" {
				backupLists = append(backupLists, policy.TaskModels[cls])
			}
		}
		backupLists = append(backupLists, policy.DefaultModels)
		for _, list := range backupLists {
			for _, m := range list {
				if len(decisions) >= s.cfg.TopK {
					break
				}
				if addedModels[m] || !servable(m) {
					continue
				}
				addedModels[m] = true
				decisions = append(decisions, autorouter.DecisionItem{
					Model:      m,
					EffortMode: effortMode,
					Effort:     effortVal,
					Reason:     "ranking_fallback",
				})
			}
		}
	}

	// jev 给出的任务类型照实上报，unknown 也是判断结果；没有判断时报所用的画像。
	taskType := route.Profile
	if decision != nil && decision.TaskType != "" {
		taskType = decision.TaskType
	}

	memoBytes, _ := jsonx.Marshal(standaloneMemo{
		Route:      route,
		Classified: classified,
	})
	if len(memoBytes) > autorouter.MaxSessionMemoBytes {
		memoBytes = nil
	}

	trace.Judgment = judgment
	record := routeTrace{
		Schema:         RouteTraceSchema,
		Engine:         traceEngine,
		RequestID:      req.RequestID,
		Build:          s.build,
		Config:         s.config,
		CatalogVersion: catalogVersionOf(snap),
		Ranking:        s.cfg.Ranking.Sources["generated_at"],
		Judgment:       judgment,
		Source:         source,
		JevLatencyMs:   jevLatencyMs,
		Jev:            jevRecord,
		Input: inputTrace{
			TokenID:    req.Caller.TokenID,
			Preference: policy.Preference,
			GroupRatio: req.Caller.EffectiveGroupRatio,
			Candidates: len(req.Candidates),
			Previous:   previousRecord,
		},
		Decision: decision,
		Trace:    trace,
		Pick:     compactPick(pick, decisions),
		Route: routeTraceOutcome{
			Profile:    route.Profile,
			Model:      route.Model,
			Effort:     effortVal,
			EffortMode: effortMode,
			Fallback:   fallbackKind,
		},
		ElapsedMs: time.Since(routeStarted).Milliseconds(),
	}
	traceBytes, err := encodeTrace(record)
	if err != nil {
		traceBytes = nil
	}
	logRoute(s.cfg.Logger, record)

	var feedback *autorouter.RouteFeedbackDirective
	if s.shouldRequestFeedback(req) {
		metaBytes, _ := jsonx.Marshal(map[string]any{
			"engine":   traceEngine,
			"judgment": judgment,
			"source":   source,
			"profile":  route.Profile,
		})
		feedback = &autorouter.RouteFeedbackDirective{
			Request: true,
			Meta:    metaBytes,
		}
	}

	return autorouter.RouteResponse{
		Decisions:   decisions,
		TaskType:    taskType,
		Reusable:    reusable,
		SessionMemo: memoBytes,
		Trace:       traceBytes,
		Feedback:    feedback,
	}
}

func (s *Service) buildPolicy(preference string, _ *autorouter.CatalogSnapshot) autorouter.Policy {
	pref := autorouter.PreferenceBalanced
	if slices.Contains(autorouter.Preferences, preference) {
		pref = preference
	}
	weights, ok := s.cfg.PreferenceWeights[pref]
	if !ok {
		weights = DefaultPreferenceWeights[pref]
	}

	var taskModels map[string][]string
	var defaultModels []string
	var taskScores map[string]map[string]float64
	if s.cfg.Ranking != nil {
		taskModels = s.cfg.Ranking.TaskModels
		defaultModels = s.cfg.Ranking.DefaultModels
		taskScores = s.cfg.Ranking.TaskScores
	}
	return autorouter.Policy{
		TaskModels:             taskModels,
		DefaultModels:          defaultModels,
		DifficultyEfforts:      s.cfg.DifficultyEfforts,
		DefaultEffort:          s.cfg.DefaultEffort,
		UpgradeBenefit:         s.cfg.UpgradeBenefit,
		ContinuationTaskChange: s.cfg.ContinuationTaskChange,
		TaskScores:             taskScores,
		Preference:             pref,
		DimensionWeights:       weights,
		Adaptive:               pref == autorouter.PreferenceBalanced,
	}
}

func (s *Service) buildRoutingCandidates(
	req *autorouter.RouteRequest,
	snap *autorouter.CatalogSnapshot,
	byModel map[string]autorouter.CandidateRouteInfo,
	servable func(string) bool,
) autorouter.Candidates {
	quoteBase := func(modelName string) (float64, bool) {
		if snap == nil {
			return 0, false
		}
		cm, found := snap.Models[modelName]
		if !found {
			return 0, false
		}
		switch cm.Pricing.Kind {
		case autorouter.CatalogPricePerToken, autorouter.CatalogPriceTiered:
		default:
			return 0, false
		}
		inPrice := cm.Pricing.InputPricePerM
		outPrice := cm.Pricing.OutputPricePerM
		if cm.Pricing.Kind == autorouter.CatalogPriceTiered && len(cm.Pricing.Tiers) > 0 {
			estTokens := req.TurnSignals.EstimatedInputTokensByFamily[cm.TokenizerFamily]
			if estTokens <= 0 {
				estTokens = 1
			}
			picked := cm.Pricing.Tiers[len(cm.Pricing.Tiers)-1]
			for _, tier := range cm.Pricing.Tiers {
				if tier.MaxInputTokens == 0 || estTokens <= tier.MaxInputTokens {
					picked = tier
					break
				}
			}
			inPrice = picked.InputPricePerM
			outPrice = picked.OutputPricePerM
		}
		groupRatio := req.Caller.EffectiveGroupRatio
		if groupRatio <= 0 {
			groupRatio = 1
		}
		if cand, ok := byModel[modelName]; ok && cand.GroupRatioOverride != nil && *cand.GroupRatioOverride > 0 {
			groupRatio = *cand.GroupRatioOverride
		}
		blended := (3*inPrice + outPrice) / 4 * groupRatio
		if blended < 0 || math.IsNaN(blended) || math.IsInf(blended, 0) {
			return 0, false
		}
		return blended, true
	}

	costsFn := func(names []string, _ string, _ bool) (map[string]autorouter.Cost, *autorouter.PreviewOutcome) {
		out := make(map[string]autorouter.Cost, len(names))
		if snap == nil {
			return out, nil
		}
		for _, name := range names {
			basePrice, priced := quoteBase(name)
			if !priced {
				continue
			}
			cand, exists := byModel[name]
			if !exists {
				continue
			}
			cm := snap.Models[name]
			mult, capScore, capKnown, chCount := estimateChannelCostAndCapacity(cand, cm.Channels)
			out[name] = autorouter.Cost{
				Price:         basePrice,
				Multiplier:    mult,
				ChannelID:     cand.PreselectedChannelID,
				Channels:      chCount,
				Source:        cand.ChannelSource,
				Capacity:      capScore,
				CapacityKnown: capKnown,
			}
		}
		return out, nil
	}

	metricsFn := func(names []string) map[string]autorouter.MetricSample {
		out := make(map[string]autorouter.MetricSample, len(names))
		if snap == nil {
			return out
		}
		for _, name := range names {
			if cm, ok := snap.Models[name]; ok {
				if cm.Metrics15m.Successes > 0 || cm.Metrics15m.Failures > 0 || cm.Metrics15m.TtftCount > 0 {
					out[name] = cm.Metrics15m
				}
			}
		}
		return out
	}

	// 网关只下发过了白名单、分组、定价与能力门控的候选，榜单里不在其中的模型没有更细的原因可说。
	why := func(name string) string {
		if autorouter.ModelAvailable(name, servable) {
			return ""
		}
		return autorouter.ReasonNotCandidate
	}

	return autorouter.Candidates{
		Available:   servable,
		Overridable: servable,
		Price:       quoteBase,
		Why:         why,
		Costs:       costsFn,
		Metrics:     metricsFn,
	}
}

func estimateChannelCostAndCapacity(cand autorouter.CandidateRouteInfo, catalogChannels []autorouter.CatalogChannel) (mult float64, capScore float64, capKnown bool, count int) {
	if len(catalogChannels) == 0 {
		return 1, 1, false, max(len(cand.AllowedChannelIDs), 1)
	}
	if cand.PreselectedChannelID > 0 {
		for _, ch := range catalogChannels {
			if ch.ChannelID == cand.PreselectedChannelID {
				m := ch.CostMultiplier
				if m <= 0 {
					m = 1
				}
				return m, ch.CapacityScore, ch.CapacityKnown, 1
			}
		}
	}

	var matched []autorouter.CatalogChannel
	var maxPrio int64 = math.MinInt64
	for _, ch := range catalogChannels {
		if len(cand.AllowedChannelIDs) > 0 && !slices.Contains(cand.AllowedChannelIDs, ch.ChannelID) {
			continue
		}
		matched = append(matched, ch)
		if ch.Priority > maxPrio {
			maxPrio = ch.Priority
		}
	}
	if len(matched) == 0 {
		return 1, 1, false, 0
	}

	var topTier []autorouter.CatalogChannel
	totalWeight := 0
	for _, ch := range matched {
		if ch.Priority == maxPrio {
			w := max(ch.Weight, 1)
			ch.Weight = w
			topTier = append(topTier, ch)
			totalWeight += w
		}
	}
	if totalWeight <= 0 {
		return 1, 1, false, len(topTier)
	}
	weightedMult := 0.0
	weightedCap := 0.0
	anyCapKnown := false
	for _, ch := range topTier {
		share := float64(ch.Weight) / float64(totalWeight)
		m := ch.CostMultiplier
		if m <= 0 {
			m = 1
		}
		weightedMult += share * m
		if ch.CapacityKnown {
			anyCapKnown = true
			weightedCap += share * ch.CapacityScore
		} else {
			weightedCap += share * 1.0
		}
	}
	return weightedMult, weightedCap, anyCapKnown, len(topTier)
}

func decisionCacheKey(tokenID int, current, previous string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{strconv.Itoa(tokenID), autorouter.QuestionsVersion, current, previous}, "\x00")))
	return hex.EncodeToString(sum[:16])
}

func (s *Service) getCachedDecision(key string) (cachedDecisionEntry, bool) {
	now := time.Now()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	entry, ok := s.decisionCache[key]
	if !ok || now.After(entry.expiresAt) {
		if ok {
			delete(s.decisionCache, key)
		}
		return cachedDecisionEntry{}, false
	}
	return entry, true
}

func (s *Service) setCachedDecision(key string, entry cachedDecisionEntry) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if len(s.decisionCache) >= defaultDecisionCacheMax {
		now := time.Now()
		for k, v := range s.decisionCache {
			if now.After(v.expiresAt) {
				delete(s.decisionCache, k)
			}
		}
		if len(s.decisionCache) >= defaultDecisionCacheMax {
			for k := range s.decisionCache {
				delete(s.decisionCache, k)
				break
			}
		}
	}
	s.decisionCache[key] = entry
}

func catalogVersionOf(snap *autorouter.CatalogSnapshot) string {
	if snap == nil {
		return ""
	}
	return snap.Version
}
