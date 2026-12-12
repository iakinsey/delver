package originfrontier

import (
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

// Retry planning uses the owner's first durable output-save observation. The source owner must
// commit the proposal with its analysis receipt; this helper never publishes
// work or acknowledges an input. Retry-After retains its existing lower-bound
// semantics, independently of the capped exponential backoff.
func planNativeHTTPRetry(work Work, response message.FetcherResponse, policy frontier.RetryPolicy, excluded bool, observedAt int64) (next *Work, unavailable bool, err error) {
	if err = policy.Validate(); err != nil {
		return nil, false, err
	}
	if response.Attempt < 0 {
		return nil, false, errors.New("negative HTTP attempt")
	}
	if !response.Retryable || excluded || response.Attempt >= policy.Limit {
		return nil, false, nil
	}
	switch response.FailureClass {
	case "excluded", "policy", "cancelled":
		return nil, false, nil
	}
	canonical, _, err := report.Normalize(response.URI)
	if err != nil {
		return nil, false, err
	}
	canonicalWork, _, e := report.Normalize(work.URL)
	if e != nil || canonical != canonicalWork {
		return nil, false, errors.New("retry outcome does not match request")
	}
	if observedAt < 1 {
		return nil, true, nil
	}
	completed := observedAt
	delay := policy.Base.Value()
	for n := 0; n < response.Attempt && delay < policy.Maximum.Value(); n++ {
		if delay > policy.Maximum.Value()/2 {
			delay = policy.Maximum.Value()
		} else {
			delay *= 2
		}
	}
	delay = min(delay, policy.Maximum.Value())
	if response.RetryAfterMS > 0 {
		after := time.Duration(math.MaxInt64)
		if response.RetryAfterMS <= math.MaxInt64/int64(time.Millisecond) {
			after = time.Duration(response.RetryAfterMS) * time.Millisecond
		}
		delay = max(delay, after)
	}
	retry := work
	retry.Retry = true
	retry.ID = 0
	retry.MessageID = ""
	retry.RequestID = ""
	retry.QueueAttempts = 0
	retry.LastError = ""
	retry.State = 0
	retry.ReadyAt = lifecycleDeadline(completed, delay)
	retry.QueuedAt = completed
	metadata := readyRequestMetadata{Attempt: response.Attempt + 1}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return nil, false, err
	}
	retry.Extra = string(raw)
	return &retry, false, nil
}
