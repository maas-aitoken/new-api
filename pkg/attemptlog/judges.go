package attemptlog

import "time"

// clientGiveUpWait is how long a client waits without seeing any content
// before its cancellation counts against the model. Over 98% of successful
// attempts have shown content by then: a stream its first content, a
// non-stream request its whole answer.
const clientGiveUpWait = 60 * time.Second

// internalErrCodeModelNotFound is the gateway error code a channel returns
// when it does not offer the requested model.
const internalErrCodeModelNotFound = "model_not_found"

// JudgesModel reports whether an attempt's outcome says how the model serves
// requests, which is what model success rates and availability measure: a
// failure counts when another model could have served the same request.
//
// Caller mistakes — malformed requests, oversized context, exhausted quota,
// and leaving before the model had a fair chance — do not count.
func JudgesModel(outcome, internalErrCode string, autoRouted, sentContent bool, elapsed time.Duration) bool {
	switch outcome {
	case OutcomeInvalidRequest:
		// A channel without the model rejects every request for it.
		if internalErrCode == internalErrCodeModelNotFound {
			return true
		}
		// auto writes the model and its reasoning into the request, so a model
		// that rejects one auto request rejects the next. A client that names
		// the model writes them for that model itself.
		return autoRouted
	case OutcomeClientCancelled:
		// Waiting this long without seeing anything is giving up on the model;
		// leaving earlier or after content arrived is the client's own choice.
		return autoRouted && !sentContent && elapsed >= clientGiveUpWait
	case OutcomeContextLengthExceeded, OutcomeQuotaExhausted:
		return false
	}
	return true
}
