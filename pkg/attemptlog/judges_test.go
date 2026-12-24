package attemptlog

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestJudgesModel(t *testing.T) {
	gaveUp := clientGiveUpWait
	for _, tt := range []struct {
		name         string
		outcome      string
		internalCode string
		autoRouted   bool
		sentContent  bool
		elapsed      time.Duration
		want         bool
	}{
		{name: "success", outcome: OutcomeOK, autoRouted: true, want: true},
		{name: "upstream error", outcome: OutcomeUpstream5xx, want: true},
		{name: "auto request rejected", outcome: OutcomeInvalidRequest, internalCode: "400", autoRouted: true, want: true},
		{name: "named request rejected", outcome: OutcomeInvalidRequest, internalCode: "400", want: false},
		{name: "named request without the model", outcome: OutcomeInvalidRequest, internalCode: internalErrCodeModelNotFound, want: true},
		{name: "auto client gave up before content", outcome: OutcomeClientCancelled, autoRouted: true, elapsed: gaveUp, want: true},
		{name: "auto client left early", outcome: OutcomeClientCancelled, autoRouted: true, elapsed: gaveUp - time.Second, want: false},
		{name: "auto client left after content", outcome: OutcomeClientCancelled, autoRouted: true, sentContent: true, elapsed: 10 * gaveUp, want: false},
		{name: "named client gave up before content", outcome: OutcomeClientCancelled, elapsed: 10 * gaveUp, want: false},
		{name: "context too long", outcome: OutcomeContextLengthExceeded, autoRouted: true, want: false},
		{name: "quota exhausted", outcome: OutcomeQuotaExhausted, autoRouted: true, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, JudgesModel(tt.outcome, tt.internalCode, tt.autoRouted, tt.sentContent, tt.elapsed))
		})
	}
}

func TestInactiveScopeStillClassifiesAutoRequest(t *testing.T) {
	restore := ConfigureForTest(false, 1)
	t.Cleanup(restore)

	scope := BeginRequest(RequestFeatures{AutoRouted: true})
	attempt := scope.BeginAttempt(nil, 0, ChannelTarget{}, nil)
	outcome := attempt.Finish(nil, FinishInput{
		Err:        errors.New("unknown parameter"),
		HTTPStatus: 400,
	})
	assert.Equal(t, OutcomeInvalidRequest, outcome)
	assert.True(t, attempt.JudgesModel())
}

func TestStreamModelNotFoundCountsAgainstModelForNamedRequest(t *testing.T) {
	restore := ConfigureForTest(false, 1)
	t.Cleanup(restore)

	scope := BeginRequest(RequestFeatures{AutoRouted: false})
	attempt := scope.BeginAttempt(nil, 0, ChannelTarget{}, nil)
	outcome := attempt.Finish(nil, FinishInput{
		StreamOutcome:     "failed",
		StreamErrorCode:   internalErrCodeModelNotFound,
		StreamErrorType:   "invalid_request_error",
		StreamErrorStatus: 404,
	})
	assert.Equal(t, OutcomeInvalidRequest, outcome)
	assert.True(t, attempt.JudgesModel())
}

func TestJudgesCodeKeepsStreamModelNotFoundForSQLMirror(t *testing.T) {
	assert.Equal(t, internalErrCodeModelNotFound,
		judgesCodeFor(FinishInput{StreamErrorCode: internalErrCodeModelNotFound}))
	assert.Equal(t, internalErrCodeModelNotFound,
		judgesCodeFor(FinishInput{StreamErrorType: internalErrCodeModelNotFound}))
	assert.Equal(t, "400", judgesCodeFor(FinishInput{InternalErrCode: "400"}))
}

func TestBuildRecordPersistsJudgesCode(t *testing.T) {
	start := time.Date(2026, 8, 27, 10, 0, 0, 0, time.UTC)
	attempt := &Attempt{startTime: start, features: RequestFeatures{}}
	record := attempt.buildRecord(nil, FinishInput{}, ClassifyInput{}, OutcomeInvalidRequest, 400,
		start.Add(time.Second), nil, judgesCodeFor(FinishInput{StreamErrorCode: internalErrCodeModelNotFound}))
	assert.Equal(t, internalErrCodeModelNotFound, record.InternalErrCode)
}
