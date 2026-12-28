package service

import (
	"errors"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupChannelFailureRateTest(t *testing.T) time.Time {
	t.Helper()
	previousEnabled := common.AutomaticDisableFailureRateEnabled
	previousWindow := common.AutomaticDisableFailureRateWindowMinutes
	previousThreshold := common.AutomaticDisableFailureRateThreshold
	previousMinAttempts := common.AutomaticDisableFailureRateMinAttempts
	previousRedisEnabled := common.RedisEnabled
	previousStates := channelFailureRateStates.values
	previousNow := channelFailureRateNow

	base := time.Now()
	common.AutomaticDisableFailureRateEnabled = true
	common.AutomaticDisableFailureRateWindowMinutes = 10
	common.AutomaticDisableFailureRateThreshold = 60
	common.AutomaticDisableFailureRateMinAttempts = 0
	common.RedisEnabled = false
	channelFailureRateStates.values = make(map[int][]channelFailureRateEvent)
	channelFailureRateNow = func() time.Time { return base }

	t.Cleanup(func() {
		common.AutomaticDisableFailureRateEnabled = previousEnabled
		common.AutomaticDisableFailureRateWindowMinutes = previousWindow
		common.AutomaticDisableFailureRateThreshold = previousThreshold
		common.AutomaticDisableFailureRateMinAttempts = previousMinAttempts
		common.RedisEnabled = previousRedisEnabled
		channelFailureRateStates.values = previousStates
		channelFailureRateNow = previousNow
	})
	return base
}

func TestChannelFailureRateGateUsesRollingWindow(t *testing.T) {
	base := setupChannelFailureRateTest(t)

	total, failures, reached := RecordChannelFailureRateResult(2001, false)
	assert.Equal(t, 1, total)
	assert.Equal(t, 0, failures)
	assert.False(t, reached)

	channelFailureRateNow = func() time.Time { return base.Add(time.Minute) }
	total, failures, reached = RecordChannelFailureRateResult(2001, true)
	assert.Equal(t, 2, total)
	assert.Equal(t, 1, failures)
	assert.False(t, reached, "50% is below the 60% gate")

	channelFailureRateNow = func() time.Time { return base.Add(2 * time.Minute) }
	total, failures, reached = RecordChannelFailureRateResult(2001, true)
	assert.Equal(t, 3, total)
	assert.Equal(t, 2, failures)
	assert.True(t, reached, "66% reaches the 60% gate")

	channelFailureRateNow = func() time.Time { return base.Add(20 * time.Minute) }
	total, failures, reached = RecordChannelFailureRateResult(2001, false)
	assert.Equal(t, 1, total, "events outside the window are discarded")
	assert.Equal(t, 0, failures)
	assert.False(t, reached)
}

func TestChannelFailureRateDisabledDoesNotRecord(t *testing.T) {
	setupChannelFailureRateTest(t)
	common.AutomaticDisableFailureRateEnabled = false

	total, failures, reached := RecordChannelFailureRateResult(2002, true)
	assert.Equal(t, 0, total)
	assert.Equal(t, 0, failures)
	assert.False(t, reached)
	assert.Empty(t, channelFailureRateStates.values)
}

func TestClearChannelFailureRateCounters(t *testing.T) {
	setupChannelFailureRateTest(t)
	_, _, _ = RecordChannelFailureRateResult(2003, true)
	require.NotEmpty(t, channelFailureRateStates.values)

	ClearChannelFailureRateCounters(2003)
	assert.Empty(t, channelFailureRateStates.values)
}

func TestIsChannelFailureForHealth(t *testing.T) {
	cases := []struct {
		name string
		err  *types.NewAPIError
		want bool
	}{
		{name: "upstream 500", err: types.NewOpenAIError(errors.New("server error"), types.ErrorCodeBadResponseStatusCode, 500), want: true},
		{name: "upstream 429", err: types.NewOpenAIError(errors.New("rate limited"), types.ErrorCodeBadResponseStatusCode, 429), want: true},
		{name: "upstream 401", err: types.NewOpenAIError(errors.New("unauthorized"), types.ErrorCodeBadResponseStatusCode, 401), want: true},
		{name: "upstream 400", err: types.NewOpenAIError(errors.New("bad request"), types.ErrorCodeBadResponseStatusCode, 400), want: false},
		{name: "upstream 404", err: types.NewOpenAIError(errors.New("not found"), types.ErrorCodeBadResponseStatusCode, 404), want: false},
		{name: "upstream refusal", err: types.NewError(errors.New("refusal"), types.ErrorCodeUpstreamRefusal), want: false},
		{name: "client cancelled", err: types.NewError(errors.New("cancelled"), types.ErrorCodeClientCancelled), want: false},
		{name: "local invalid request", err: types.NewError(errors.New("invalid request"), types.ErrorCodeInvalidRequest), want: false},
		{name: "transport failure", err: types.NewError(errors.New("dial tcp failed"), types.ErrorCodeDoRequestFailed), want: true},
		{name: "channel key error", err: types.NewError(errors.New("no available key"), types.ErrorCodeChannelNoAvailableKey), want: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.want, IsChannelFailureForHealth(testCase.err))
		})
	}
	assert.False(t, IsChannelFailureForHealth(nil))
}

func TestChannelFailureRateGateRequiresMinimumAttempts(t *testing.T) {
	setupChannelFailureRateTest(t)
	common.AutomaticDisableFailureRateMinAttempts = 3

	_, _, reached := RecordChannelFailureRateResult(2004, true)
	assert.False(t, reached, "1 failing attempt is below the minimum attempts")
	_, _, reached = RecordChannelFailureRateResult(2004, true)
	assert.False(t, reached, "2 failing attempts are below the minimum attempts")
	_, _, reached = RecordChannelFailureRateResult(2004, true)
	assert.True(t, reached, "3 failing attempts reach both conditions")

	common.AutomaticDisableFailureRateMinAttempts = 4
	_, _, reached = RecordChannelFailureRateResult(2005, true)
	assert.False(t, reached)
	_, _, reached = RecordChannelFailureRateResult(2005, true)
	_, _, reached = RecordChannelFailureRateResult(2005, true)
	assert.False(t, reached)
	_, _, reached = RecordChannelFailureRateResult(2005, true)
	assert.True(t, reached)

	common.AutomaticDisableFailureRateMinAttempts = 0
	_, _, reached = RecordChannelFailureRateResult(2006, true)
	assert.True(t, reached, "0 turns off the minimum attempts condition")
}
