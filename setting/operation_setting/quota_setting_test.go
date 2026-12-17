package operation_setting

import (
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 单日告警默认阈值是管理员在系统设置页配置的 quota 整数（key 走 config 系统的
// quota_setting. 前缀）。校验必须拦住会让「平台默认」变成不限额或负数的值，
// 同时容忍 config 系统存整数时产生的 "2.000000" 这类 float 字符串。
func TestValidateQuotaOptionDailySpendDefault(t *testing.T) {
	const key = "quota_setting.daily_spend_default_quota"
	for _, tc := range []struct {
		name  string
		value string
		ok    bool
	}{
		{name: "正整数", value: "500000", ok: true},
		{name: "config 系统的 float 字符串整数值", value: "500000.000000", ok: true},
		{name: "默认值上限内", value: strconv.Itoa(int(500 * common.QuotaPerUnit)), ok: true},
		{name: "0 不允许（等于关掉平台默认）", value: "0", ok: false},
		{name: "负数", value: "-1", ok: false},
		{name: "非整数", value: "500.5", ok: false},
		{name: "超过 MaxQuota", value: strconv.FormatInt(int64(common.MaxQuota)+1, 10), ok: false},
		{name: "非数字", value: "abc", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateQuotaOption(key, tc.value)
			if tc.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// struct 默认值要落在校验允许的范围内，否则全新部署启动即带着一个连自己校验都
// 通不过的值。也确认它确实是 quota 单位（与 remain_quota 同单位）的正数。
func TestDailySpendDefaultQuotaDefaultIsValid(t *testing.T) {
	def := GetQuotaSetting().DailySpendDefaultQuota
	require.Positive(t, def)
	assert.Equal(t, int(500*common.QuotaPerUnit), def)
	assert.NoError(t, ValidateQuotaOption("quota_setting.daily_spend_default_quota", strconv.Itoa(def)))
}
