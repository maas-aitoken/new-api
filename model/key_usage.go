package model

import (
	"context"
	"errors"
	"math"

	"github.com/QuantumNous/new-api/common"
	"github.com/tidwall/gjson"
)

// KeyUsagePeriod spans observed calls at one rate.
type KeyUsagePeriod struct {
	Model       string
	Multiplier  float64
	First, Last int64
	UsageMetrics
}

type KeyChannelUsage struct {
	ID              int
	Name            string
	DiscountChanged bool
	Periods         []KeyUsagePeriod
	UsageMetrics
}

type KeyUsageReport struct {
	TokenID   int
	TokenName string
	Channels  []KeyChannelUsage
	UsageMetrics
}

var ErrAmbiguousTokenName = errors.New("multiple tokens have the same name")

// GetKeyUsage reads individual logs to preserve rate changes within an hour.
func GetKeyUsage(ctx context.Context, userID, tokenID int, tokenName string, start, end int64) (*KeyUsageReport, error) {
	query := DB.WithContext(ctx).Model(&Token{}).Select("id, name").Where("user_id = ?", userID)
	if tokenID > 0 {
		query = query.Where("id = ?", tokenID)
	} else if tokenName == "" {
		return nil, nil
	} else if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		// Match case and accents even under insensitive collations.
		query = query.Where("BINARY name = ?", tokenName)
	} else {
		query = query.Where("name = ?", tokenName)
	}
	var matches []struct {
		ID   int
		Name string
	}
	if err := query.Limit(2).Find(&matches).Error; err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, nil
	}
	if len(matches) > 1 {
		return nil, ErrAmbiguousTokenName
	}
	tokenID = matches[0].ID

	rows, err := logReadQueryDB(LOG_DB.WithContext(ctx)).Model(&Log{}).
		Select("channel_id, model_name, created_at, quota, prompt_tokens, completion_tokens, COALESCE(other, '')").
		Where("user_id = ? AND token_id = ? AND type = ? AND created_at >= ? AND created_at <= ?", userID, tokenID, LogTypeConsume, start, end).
		Order("channel_id, model_name, created_at, id, request_id").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	report := &KeyUsageReport{TokenID: tokenID, TokenName: matches[0].Name}
	var ids []int
	var channel *KeyChannelUsage
	var period *KeyUsagePeriod
	for rows.Next() {
		var id int
		var name, other string
		var ts, quota, input, output int64
		if err := rows.Scan(&id, &name, &ts, &quota, &input, &output, &other); err != nil {
			return nil, err
		}
		if channel == nil || channel.ID != id {
			ids = append(ids, id)
			report.Channels = append(report.Channels, KeyChannelUsage{ID: id})
			channel = &report.Channels[len(report.Channels)-1]
			period = nil
		}
		multiplier := gjson.Get(other, "cost_multiplier").Float()
		if multiplier <= 0 || math.IsNaN(multiplier) || math.IsInf(multiplier, 0) {
			multiplier = 1
		}
		delta := gjson.Get(other, "list_quota_delta")
		list := quota + delta.Int()
		// Older logs only stored the multiplier.
		if !delta.Exists() && multiplier != 1 && quota > 0 {
			list = int64(common.QuotaRound(float64(quota) / multiplier))
		}
		if gjson.Get(other, "usage_semantic").String() == "anthropic" {
			write := gjson.Get(other, "cache_write_tokens").Int()
			if write <= 0 {
				write = gjson.Get(other, "cache_creation_tokens").Int()
			}
			input += gjson.Get(other, "cache_tokens").Int() + write
		}
		if period == nil || period.Model != name || period.Multiplier != multiplier {
			if period != nil && period.Model == name {
				channel.DiscountChanged = true
			}
			channel.Periods = append(channel.Periods, KeyUsagePeriod{Model: name, Multiplier: multiplier, First: ts})
			period = &channel.Periods[len(channel.Periods)-1]
		}
		period.Last = ts
		m := UsageMetrics{RequestCount: 1, Quota: quota, ListQuota: list, InputTokens: input, CompletionTokens: output, TokenUsed: input + output}
		period.add(m)
		channel.add(m)
		report.add(m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		var names []struct {
			ID   int
			Name string
		}
		if err := DB.WithContext(ctx).Model(&Channel{}).Select("id, name").Where("id IN ?", ids).Find(&names).Error; err != nil {
			return nil, err
		}
		byID := make(map[int]string, len(names))
		for _, row := range names {
			byID[row.ID] = row.Name
		}
		for i := range report.Channels {
			report.Channels[i].Name = byID[report.Channels[i].ID]
		}
	}
	return report, nil
}
