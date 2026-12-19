package controller

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

type autoRouteLogListItem struct {
	model.AutoRouteLog
	Feedback *service.AutoFeedbackView `json:"feedback,omitempty"`
}

// autoRouteLogView 是单条选路日志的响应：detail 是解码后的对象，而不是一段 JSON 文本。
type autoRouteLogView struct {
	model.AutoRouteLog
	Detail   map[string]any            `json:"detail"`
	Feedback *service.AutoFeedbackView `json:"feedback,omitempty"`
}

// GetAutoRouteLogs 返回 auto 请求的选路日志列表，列表不带 detail。
// /self 路由只返回当前用户自己的留痕，并剥离内部灰度策略与实验标签，同时拦截对 _auto_* 标签的侧信道探测。
func GetAutoRouteLogs(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	startTime, _ := strconv.ParseInt(c.Query("start_time"), 10, 64)
	endTime, _ := strconv.ParseInt(c.Query("end_time"), 10, 64)
	userID, _ := strconv.Atoi(c.Query("user_id"))
	self := c.FullPath() == "/api/auto-route-logs/self"
	if self {
		userID = c.GetInt("id")
	}

	requestParams := strings.TrimSpace(c.Query("request_params"))
	if self {
		if strings.Contains(strings.ToLower(requestParams), "_auto_") {
			common.ApiSuccess(c, gin.H{
				"items":     []model.AutoRouteLog{},
				"total":     0,
				"page":      pageInfo.GetPage(),
				"page_size": pageInfo.GetPageSize(),
			})
			return
		}
	} else if requestParams == "" {
		if strategy := strings.TrimSpace(c.Query("strategy")); strategy != "" {
			if encoded, err := common.Marshal(strategy); err == nil {
				requestParams = `"_auto_strategy":` + string(encoded)
			}
		} else if experiment := strings.TrimSpace(c.Query("experiment")); experiment != "" {
			if encoded, err := common.Marshal(experiment); err == nil {
				requestParams = `"_auto_exp":` + string(encoded)
			}
		}
	}

	logs, total, err := model.GetAutoRouteLogs(model.AutoRouteLogQuery{
		RequestId:     c.Query("request_id"),
		RequestParams: requestParams,
		UserId:        userID,
		Model:         c.Query("model"),
		Outcome:       c.Query("outcome"),
		Judgment:      c.Query("judgment"),
		TaskType:      c.Query("task_type"),
		StartTime:     startTime,
		EndTime:       endTime,
		Offset:        pageInfo.GetStartIdx(),
		Limit:         pageInfo.GetPageSize(),
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if self {
		for i := range logs {
			logs[i].RequestParams = stripInternalAutoParams(logs[i].RequestParams)
		}
	}
	reqIDs := make([]string, 0, len(logs))
	for _, item := range logs {
		if item.RequestId != "" {
			reqIDs = append(reqIDs, item.RequestId)
		}
	}
	feedbackMap, fbErr := model.GetLatestAutoRouteFeedbacksByRouteRequestIds(reqIDs)
	if fbErr != nil {
		// 生产 CK 未建 auto_route_feedbacks 表前平滑降级，不影响选路日志正常浏览。
		common.SysLog("failed to query auto route feedbacks for list: " + fbErr.Error())
	}
	items := make([]autoRouteLogListItem, len(logs))
	for i, item := range logs {
		items[i] = autoRouteLogListItem{AutoRouteLog: item}
		if fb, ok := feedbackMap[item.RequestId]; ok {
			items[i].Feedback = service.BuildAutoFeedbackView(fb, self)
		}
	}
	common.ApiSuccess(c, gin.H{
		"items":     items,
		"total":     total,
		"page":      pageInfo.GetPage(),
		"page_size": pageInfo.GetPageSize(),
	})
}

// GetAutoRouteLog 返回一次请求的选路过程。
// /self 路由只能看自己的留痕，且自动脱敏剥离策略 ID、A/B 实验分组、回退标记、Shadow 暗跑对比及算法内部 trace。
func GetAutoRouteLog(c *gin.Context) {
	self := c.FullPath() == "/api/auto-route-logs/self/:request_id"
	log, found, err := model.GetAutoRouteLogByRequestId(c.Param("request_id"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if found && self && log.UserId != c.GetInt("id") {
		found = false
	}
	if !found {
		common.ApiSuccess(c, nil)
		return
	}
	if self {
		log.RequestParams = stripInternalAutoParams(log.RequestParams)
	}
	view := autoRouteLogView{AutoRouteLog: log}
	if err := common.UnmarshalJsonStr(log.Detail, &view.Detail); err != nil {
		view.Detail = nil
	} else if self && view.Detail != nil {
		sanitizeSelfAutoRouteDetail(view.Detail)
	}
	if fb, fbFound, fbErr := model.GetLatestAutoRouteFeedbackByRequestId(log.RequestId); fbErr != nil {
		common.SysLog("failed to query auto route feedback for detail: " + fbErr.Error())
	} else if fbFound {
		view.Feedback = service.BuildAutoFeedbackView(fb, self)
	}
	common.ApiSuccess(c, view)
}

func stripInternalAutoParams(raw string) string {
	if strings.TrimSpace(raw) == "" || !strings.Contains(raw, "_auto_") {
		return raw
	}
	var parsed map[string]any
	if err := common.UnmarshalJsonStr(raw, &parsed); err != nil || len(parsed) == 0 {
		return raw
	}
	maps.DeleteFunc(parsed, func(k string, _ any) bool {
		return strings.HasPrefix(k, "_auto_")
	})
	if len(parsed) == 0 {
		return ""
	}
	encoded, err := common.Marshal(parsed)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func sanitizeSelfAutoRouteDetail(detail map[string]any) {
	delete(detail, "strategy_trace")
	delete(detail, "shadow")
	delete(detail, "shadows")
	delete(detail, "decisions")
	if res, ok := detail["result"].(map[string]any); ok {
		delete(res, "strategy_id")
		delete(res, "experiment_id")
		delete(res, "variant")
		delete(res, "fallback_from")
		delete(res, "fallback_reason")
		delete(res, "strategy_latency_ms")
	}
	if trunc, ok := detail["truncated"].(map[string]any); ok {
		if fields, ok := trunc["fields"].([]any); ok {
			kept := slices.DeleteFunc(fields, func(v any) bool {
				s, _ := v.(string)
				return s == "strategy_trace" || s == "shadow.strategy_trace" || s == "shadows.strategy_trace" || s == "decisions"
			})
			if len(kept) == 0 {
				delete(trunc, "fields")
			} else {
				trunc["fields"] = kept
			}
		}
	}
}
