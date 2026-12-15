package standalone

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"runtime/debug"
	"strings"

	"autorouterd/autorouter"
	"autorouterd/internal/jsonx"
)

// RouteTraceSchema 标识响应 trace 的结构。网关把 trace 原样存进选路日志的 strategy_trace，
// 前端认出这个 schema 后按内置算法的步骤展示整个选路过程。
const RouteTraceSchema = "autorouterd.trace/v1"

const (
	traceEngine = "standalone_autorouterd"
	// traceBandKeep 是 trace 里保留的效用对比行数。上百个候选的完整对比表有几十 KB，
	// 而网关的选路详情超过 32KB 时先整块丢掉 strategy_trace，所以只留效用最高的这些行和 Top-K 成员。
	traceBandKeep = 10
	// traceDecimals 是 trace 里小数保留的位数。
	traceDecimals = 4
)

// Build 是构建号，经 -ldflags "-X autorouterd/standalone.Build=<git sha>" 写入；没写入时取 Go 构建时
// 记下的 VCS 修订号，都取不到时为 dev。
var Build string

// routeTrace 是一次选路的完整留痕，随响应的 trace 交给网关。不含指令原文，原文在网关的 Langfuse 里。
type routeTrace struct {
	Schema    string `json:"schema"`
	Engine    string `json:"engine"`
	RequestID string `json:"request_id,omitempty"`
	// Build、Config、CatalogVersion 和 Ranking 标出产生这条记录的算法版本、配置、目录和榜单，
	// 迭代时据此把不同版本的选路结果分开统计。
	Build          string               `json:"build"`
	Config         string               `json:"config"`
	CatalogVersion string               `json:"catalog_version"`
	Ranking        string               `json:"ranking,omitempty"`
	ElapsedMs      int64                `json:"elapsed_ms"`
	Judgment       string               `json:"judgment"`
	Source         string               `json:"source"`
	JevLatencyMs   int64                `json:"jev_latency_ms"`
	Jev            *jevTrace            `json:"jev,omitempty"`
	Input          inputTrace           `json:"input"`
	Decision       *autorouter.Decision `json:"decision,omitempty"`
	Trace          autorouter.Trace     `json:"trace"`
	Pick           *pickTrace           `json:"pick,omitempty"`
	Route          routeTraceOutcome    `json:"route"`
}

// jevTrace 是这次调用 jev 的结果；没调 jev 时整项为空。
type jevTrace struct {
	Model    string   `json:"model,omitempty"`
	ServerMs *float64 `json:"server_ms,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// inputTrace 是网关给的、影响选路的请求特征。
type inputTrace struct {
	TokenID    int            `json:"token_id"`
	Preference string         `json:"preference"`
	GroupRatio float64        `json:"group_ratio"`
	Candidates int            `json:"candidates"`
	Previous   *previousTrace `json:"previous,omitempty"`
}

// previousTrace 是会话上一轮的路由。
type previousTrace struct {
	autorouter.Route
	Classified bool `json:"classified,omitempty"`
	// From 是上一轮路由的出处：网关账本 last_turn，或本服务代存的 memo。
	From string `json:"from"`
	// Ignored 表示上一轮没拿到判断而这一轮拿到了，于是不沿用它，重新按榜单选。
	Ignored bool `json:"ignored,omitempty"`
}

// pickTrace 是效用对比；Band 只留前 traceBandKeep 行和 Top-K 成员，BandTotal 是完整对比的行数。
type pickTrace struct {
	autorouter.Pick
	BandTotal int `json:"band_total"`
}

// routeTraceOutcome 是最终交给网关的首选路由。
type routeTraceOutcome struct {
	Profile    string `json:"profile,omitempty"`
	Model      string `json:"model"`
	Effort     string `json:"effort,omitempty"`
	EffortMode string `json:"effort_mode"`
	// Fallback 为 first_candidate 时，榜单里没有一个模型在候选里，退回网关给的第一个候选。
	Fallback string `json:"fallback,omitempty"`
}

const fallbackFirstCandidate = "first_candidate"

// jevErrorSummary 是写进留痕和日志的 jev 错误：只留状态码或传输层原因，不带 jev 的响应正文
// （可能回显指令）和端点 URL。
func jevErrorSummary(err error) string {
	var status *autorouter.StatusError
	if errors.As(err, &status) {
		return fmt.Sprintf("jev returned %d", status.Code)
	}
	var transport *url.Error
	if errors.As(err, &transport) {
		return transport.Err.Error()
	}
	return err.Error()
}

// compactPick 留下效用最高的 traceBandKeep 行，以及排在后面但进了 Top-K 的行。
func compactPick(pick *autorouter.Pick, decisions []autorouter.DecisionItem) *pickTrace {
	if pick == nil {
		return nil
	}
	inTopK := make(map[string]bool, len(decisions))
	for _, item := range decisions {
		inTopK[item.Model] = true
	}
	out := &pickTrace{Pick: *pick, BandTotal: len(pick.Band)}
	out.Band = make([]autorouter.Candidate, 0, min(len(pick.Band), traceBandKeep))
	for i, candidate := range pick.Band {
		if i < traceBandKeep || inTopK[candidate.Model] {
			out.Band = append(out.Band, candidate)
		}
	}
	return out
}

// encodeTrace 编码留痕，小数保留 traceDecimals 位。
func encodeTrace(trace routeTrace) ([]byte, error) {
	raw, err := jsonx.Marshal(trace)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var tree any
	if err := decoder.Decode(&tree); err != nil {
		return nil, err
	}
	return jsonx.Marshal(roundNumbers(tree))
}

func roundNumbers(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			v[key] = roundNumbers(item)
		}
	case []any:
		for i, item := range v {
			v[i] = roundNumbers(item)
		}
	case json.Number:
		if !strings.ContainsAny(v.String(), ".eE") {
			return v
		}
		if f, err := v.Float64(); err == nil {
			return roundTo(f)
		}
	}
	return value
}

func buildRevision() string {
	if Build != "" {
		return Build
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	revision, modified := "", false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if revision == "" {
		return "dev"
	}
	revision = revision[:min(len(revision), 9)]
	if modified {
		revision += "-dirty"
	}
	return revision
}

// configFingerprint 摘要所有影响选路结果的配置：榜单、权重、档位、阈值、Top-K、送给 jev 的文本长度、
// jev 端点与模型和问题版本，不含任何密钥。
func configFingerprint(cfg Config) string {
	raw, _ := jsonx.Marshal(map[string]any{
		"ranking":                  cfg.Ranking,
		"preference_weights":       cfg.PreferenceWeights,
		"difficulty_efforts":       cfg.DifficultyEfforts,
		"default_effort":           cfg.DefaultEffort,
		"upgrade_benefit":          cfg.UpgradeBenefit,
		"continuation_task_change": cfg.ContinuationTaskChange,
		"top_k":                    cfg.TopK,
		"max_runes":                cfg.MaxRunes,
		"previous_max_runes":       cfg.PreviousMaxRunes,
		"jev_endpoint":             cfg.JevEndpoint,
		"jev_model":                cfg.JevModel,
		"jev_timeout_ms":           cfg.JevTimeout.Milliseconds(),
		"questions_version":        autorouter.QuestionsVersion,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:4])
}

// logRoute 往 stdout 写一行选路摘要，完整过程在网关的选路日志里，按 request_id 找。
func logRoute(logger *slog.Logger, trace routeTrace) {
	attrs := []any{
		"request_id", trace.RequestID,
		"build", trace.Build,
		"config", trace.Config,
		"judgment", trace.Judgment,
		"source", trace.Source,
		"model", trace.Route.Model,
		"effort_mode", trace.Route.EffortMode,
		"candidates", trace.Input.Candidates,
		"elapsed_ms", trace.ElapsedMs,
	}
	if trace.Route.Effort != "" {
		attrs = append(attrs, "effort", trace.Route.Effort)
	}
	if trace.Route.Fallback != "" {
		attrs = append(attrs, "fallback", trace.Route.Fallback)
	}
	if trace.Jev != nil {
		attrs = append(attrs, "jev_ms", trace.JevLatencyMs)
	}
	if d := trace.Decision; d != nil {
		attrs = append(attrs, "task_type", d.TaskType, "difficulty", d.Difficulty)
		if d.TaskChange != nil {
			attrs = append(attrs, "task_change", roundTo(*d.TaskChange))
		}
		if d.LargerModelBenefit != nil {
			attrs = append(attrs, "benefit", roundTo(*d.LargerModelBenefit))
		}
	}
	if p := trace.Pick; p != nil {
		if p.Need != nil {
			attrs = append(attrs, "need", roundTo(*p.Need))
		}
		top := make([]string, 0, 3)
		for _, candidate := range p.Band[:min(len(p.Band), 3)] {
			top = append(top, fmt.Sprintf("%s:%.4f", candidate.Model, candidate.Utility))
		}
		attrs = append(attrs, "top", top)
	}
	logger.Info("route", attrs...)
}

func roundTo(f float64) float64 {
	scale := math.Pow10(traceDecimals)
	return math.Round(f*scale) / scale
}
