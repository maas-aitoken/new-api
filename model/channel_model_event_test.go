package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChannelModelEventsCanBeFilteredAndCleanedUp(t *testing.T) {
	require.NoError(t, DB.Exec("DELETE FROM channel_model_events").Error)
	t.Cleanup(func() { DB.Exec("DELETE FROM channel_model_events") })
	events := []ChannelModelEvent{
		{ChannelId: 1, ChannelName: "east", Model: "model-a", Event: ChannelModelEventDisabled, StatusCode: 429, CreatedAt: 100},
		{ChannelId: 1, ChannelName: "east", Model: "model-a", Event: ChannelModelEventProbeSuccess, SuccessCount: 1, CreatedAt: 200},
		{ChannelId: 2, ChannelName: "west", Model: "model-b", Event: ChannelModelEventRecovered, CreatedAt: 300},
	}
	for index := range events {
		require.NoError(t, RecordChannelModelEvent(&events[index]))
	}

	filtered, total, err := GetChannelModelEvents(ChannelModelEventQuery{
		ChannelId: 1, Model: "model-a", Event: ChannelModelEventProbeSuccess, StartTime: 150, EndTime: 250, Limit: 20,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, filtered, 1)
	assert.Equal(t, 1, filtered[0].SuccessCount)

	deleted, err := CleanupChannelModelEvents(250)
	require.NoError(t, err)
	assert.Equal(t, int64(2), deleted)
	remaining, total, err := GetChannelModelEvents(ChannelModelEventQuery{Limit: 20})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, remaining, 1)
	assert.Equal(t, ChannelModelEventRecovered, remaining[0].Event)
}

func TestChannelModelEventsSeparateAlertRuleEventsFromCircuitBreakerEvents(t *testing.T) {
	require.NoError(t, DB.Exec("DELETE FROM channel_model_events").Error)
	t.Cleanup(func() { DB.Exec("DELETE FROM channel_model_events") })
	events := []ChannelModelEvent{
		{ChannelId: 1, Model: "model-a", Event: ChannelModelEventDisabled, CreatedAt: 100},
		{ChannelId: 1, Model: "model-a", Event: ChannelModelEventRuleAlert, CreatedAt: 200},
		{ChannelId: 1, Model: "-", Event: ChannelModelEventRuleChannelDisabled, CreatedAt: 300},
	}
	for index := range events {
		require.NoError(t, RecordChannelModelEvent(&events[index]))
	}

	breaker, total, err := GetChannelModelEvents(ChannelModelEventQuery{Limit: 20})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, breaker, 1)
	assert.Equal(t, ChannelModelEventDisabled, breaker[0].Event)

	rules, total, err := GetChannelModelEvents(ChannelModelEventQuery{RuleEvents: true, Limit: 20})
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	require.Len(t, rules, 2)
	assert.Equal(t, ChannelModelEventRuleChannelDisabled, rules[0].Event)
	assert.Equal(t, ChannelModelEventRuleAlert, rules[1].Event)
}
