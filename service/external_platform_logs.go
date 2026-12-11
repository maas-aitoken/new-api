package service

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// ExternalUserLogQuery is a search of the self log page on an external platform.
type ExternalUserLogQuery struct {
	Platform       string
	UserID         int
	Page           int
	PageSize       int
	Type           int
	StartTimestamp int64
	EndTimestamp   int64
	ModelName      string
	Group          string
	RequestID      string
	AutoRouted     *bool
}

// The totals of a search are summed from its logs, read at most this many pages deep.
const externalUserLogStatPages = 20

// externalUserLogSource is a user's logs on an external platform: the own account's when it is
// synced, and the iSelf requests of the synced forwarding accounts.
type externalUserLogSource struct {
	config     ExternalPlatformConfig
	username   string
	ownSynced  bool
	forwarders []string
}

func loadExternalUserLogSource(platform string, userID int) (*externalUserLogSource, error) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	configs, err := LoadExternalPlatformConfigs()
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(configs, func(config ExternalPlatformConfig) bool { return config.Name == platform })
	if index < 0 {
		return nil, errors.New("Unknown platform")
	}
	config := configs[index]
	// A mapped account name, else the email prefix iSelf requests carry, else the username.
	username := ""
	mapped := make([]string, 0)
	for name, id := range config.UserMap {
		if id == userID {
			mapped = append(mapped, normalizeExternalUsername(name))
		}
	}
	if len(mapped) > 0 {
		slices.Sort(mapped)
		username = mapped[0]
	} else {
		user, err := model.GetUserById(userID, false)
		if err != nil {
			return nil, err
		}
		username = normalizeExternalUsername(user.Email)
		if username == "" {
			username = normalizeExternalUsername(user.Username)
		}
	}
	return &externalUserLogSource{
		config: config, username: username, forwarders: externalIselfForwarders(config),
		ownSynced: username != "" && externalUserAllowed(config.AllowedUsers, username),
	}, nil
}

// visible reports whether the user may see a log the remote listed under the user's name.
func (source *externalUserLogSource) visible(log *model.Log) bool {
	if log == nil {
		return false
	}
	forwarder := model.IselfLogForwarder(log)
	if forwarder == "" {
		return source.ownSynced
	}
	return slices.Contains(source.forwarders, normalizeExternalUsername(forwarder))
}

// values is the remote admin log search for query; ok is false when the user can see nothing.
func (source *externalUserLogSource) values(query ExternalUserLogQuery) (url.Values, bool) {
	if source.username == "" || (!source.ownSynced && len(source.forwarders) == 0) {
		return nil, false
	}
	values := url.Values{"username": {source.username}}
	// Without the own account, one forwarder narrows the search to its iSelf requests.
	if !source.ownSynced && len(source.forwarders) == 1 {
		values.Set("iself_email", source.forwarders[0])
	}
	if query.Type != 0 {
		values.Set("type", strconv.Itoa(query.Type))
	}
	if query.StartTimestamp > 0 {
		values.Set("start_timestamp", strconv.FormatInt(query.StartTimestamp, 10))
	}
	if query.EndTimestamp > 0 {
		values.Set("end_timestamp", strconv.FormatInt(query.EndTimestamp, 10))
	}
	for key, value := range map[string]string{"model_name": query.ModelName, "group": query.Group, "request_id": query.RequestID} {
		if value != "" {
			values.Set(key, value)
		}
	}
	if query.AutoRouted != nil {
		values.Set("auto_routed", strconv.FormatBool(*query.AutoRouted))
	}
	return values, true
}

func (source *externalUserLogSource) page(ctx context.Context, values url.Values, page, pageSize int) ([]*model.Log, int64, error) {
	values.Set("p", strconv.Itoa(page))
	values.Set("page_size", strconv.Itoa(pageSize))
	var payload externalLogPage
	if err := externalGet(ctx, source.config, "/api/log/", values, &payload); err != nil {
		return nil, 0, err
	}
	if !payload.Success && payload.Message != "" {
		return nil, 0, errors.New(payload.Message)
	}
	return payload.Data.Items, payload.Data.Total, nil
}

// ListExternalUserLogs lists a user's logs on an external platform, newest first.
func ListExternalUserLogs(ctx context.Context, query ExternalUserLogQuery) ([]*model.Log, int64, error) {
	source, err := loadExternalUserLogSource(query.Platform, query.UserID)
	if err != nil {
		return nil, 0, err
	}
	values, ok := source.values(query)
	if !ok {
		return []*model.Log{}, 0, nil
	}
	logs, total, err := source.page(ctx, values, query.Page, query.PageSize)
	if err != nil {
		return nil, 0, err
	}
	logs = slices.DeleteFunc(logs, func(log *model.Log) bool { return !source.visible(log) })
	model.FormatExternalUserLogs(logs, (query.Page-1)*query.PageSize, query.UserID)
	return logs, total, nil
}

// GetExternalUserLogStat totals the consume logs ListExternalUserLogs would list.
func GetExternalUserLogStat(ctx context.Context, query ExternalUserLogQuery) (map[string]any, error) {
	stat := map[string]any{"quota": 0, "list_quota": 0, "rpm": 0, "tpm": 0, "total_count": 0, "fast_count": 0, "fast_ratio": 0.0}
	source, err := loadExternalUserLogSource(query.Platform, query.UserID)
	if err != nil {
		return nil, err
	}
	query.Type = model.LogTypeConsume
	values, ok := source.values(query)
	if !ok {
		return stat, nil
	}
	const pageSize = 1000
	var quota, listQuota, total, fast, rpm, tpm int64
	recent := time.Now().Add(-60 * time.Second).Unix()
	for page := 1; page <= externalUserLogStatPages; page++ {
		logs, _, err := source.page(ctx, values, page, pageSize)
		if err != nil {
			return nil, err
		}
		for _, log := range logs {
			if !source.visible(log) {
				continue
			}
			var other map[string]any
			_ = common.UnmarshalJsonStr(log.Other, &other)
			delta, _ := other["list_quota_delta"].(float64)
			quota += int64(log.Quota)
			listQuota += int64(log.Quota) + int64(delta)
			total++
			if log.FastMode {
				fast++
			}
			if log.CreatedAt >= recent {
				rpm++
				tpm += int64(log.PromptTokens + log.CompletionTokens)
			}
		}
		if len(logs) < pageSize {
			break
		}
	}
	stat["quota"], stat["list_quota"], stat["total_count"], stat["fast_count"], stat["rpm"], stat["tpm"] = quota, listQuota, total, fast, rpm, tpm
	if total > 0 {
		stat["fast_ratio"] = float64(fast) / float64(total)
	}
	return stat, nil
}
