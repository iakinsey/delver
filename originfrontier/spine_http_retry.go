package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

var nativeRetryPolicyKey = []byte("native-http/retry-policy")

func (s *SpineStore) ConfigureHTTPRetries(ctx context.Context, policy frontier.RetryPolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	err = s.submit(ctx, spineRequest{committed: func() { s.httpRetryPolicy.Store(&policy) }, apply: func(v *spineView, batch *pebble.Batch) error {
		old, e := s.preparedURLValue(v, nativeRetryPolicyKey)
		if e != nil {
			return e
		}
		if bytes.Equal(old, raw) {
			return errSpineAlreadyCommitted
		}
		if e = s.requirePreparedFormat(v, batch, 25); e != nil {
			return e
		}
		return preparedURLSet(v, batch, nativeRetryPolicyKey, raw)
	}}).err
	if err == nil {
		s.httpRetryPolicy.Store(&policy)
	}
	return err
}

// Retry publication shares the durable output-save transaction. A replay of a
// saved delivery cannot create another retry, and no analysis queue interface
// or request payload changes. Protection authorizes the same destination again
// before its eventual dispatch and before all retained writes.
func (s *SpineStore) prepareHTTPRetries(v *spineView, batch *pebble.Batch, id string, work Work, outputs []types.Message) error {
	policy := s.httpRetryPolicy.Load()
	if policy == nil {
		return nil
	}
	for index, output := range outputs {
		var response message.FetcherResponse
		if err := json.Unmarshal(output.Message, &response); err != nil {
			return err
		}
		observedAt := s.clockNow().UnixNano()
		next, unavailable, err := planNativeHTTPRetry(work, response, *policy, false, observedAt)
		if err != nil {
			return err
		}
		if unavailable {
			return errors.New("HTTP retry requires the original completion timestamp")
		}
		if err = s.prepareNativeOriginOutcome(v, batch, work.Origin, response, *policy, observedAt); err != nil {
			return err
		}
		if next == nil {
			continue
		}
		// Fetch workers normally emit one response. Distinct output slots still
		// own independent deterministic receipts for supported composite deliveries.
		identity := httpRetryIdentity(id, index)
		if _, err = s.prepareAppend(v, batch, identity, []Work{*next}); err != nil {
			return err
		}
	}
	return nil
}

func httpRetryIdentity(id string, index int) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("http-retry-%x-%d", sum, index)
}
