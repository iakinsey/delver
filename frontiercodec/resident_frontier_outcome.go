package frontiercodec

// Outcomes change owner-held request/origin state and append one durable event.
// Cold history is not consulted to reconstruct the request lifecycle. Reporting
// and detector delivery are completed through resident_outcome_metrics.go before
// the existing worker can acknowledge an outcome or analysis delivery.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/iakinsey/delver/types/message"
)

type residentOutcomeReceipt struct {
	Delivery       string
	Digest         string
	URLID          int64
	Host           string
	Terminal       bool
	RecordRepeated bool
	Sequence       uint64
}

func residentOutcomeKey(delivery string) []byte { return []byte("resident/outcome/" + delivery) }
func validateResidentOutcome(c ResidentChange) error {
	o := c.Outcome
	if o == nil {
		return nil
	}
	if c.Candidate == nil || c.ExpectedRevision == nil || o.URLID != c.Row.ID || o.Sequence != 0 || o.Host != c.Candidate.Request.Host || o.Delivery != outcomeDelivery(message.FetcherResponse{FetcherRequest: c.Candidate.Request}) || len(o.Digest) != 64 || len(o.Delivery) != 64 || o.Terminal != (c.State == "terminal") || o.RecordRepeated != o.Terminal {
		return errors.New("invalid resident outcome event")
	}
	if _, err := hex.DecodeString(o.Digest); err != nil {
		return err
	}
	if _, err := hex.DecodeString(o.Delivery); err != nil {
		return err
	}
	if !o.Terminal && c.State != "retry_wait" {
		return errors.New("outcome must complete or schedule retry")
	}
	return nil
}
func (s *ResidentFrontier) readOutcome(ctx context.Context, shard int, delivery, digest string) (residentOutcomeReceipt, error) {
	raw, err := s.engines[shard].Get(ctx, residentOutcomeKey(delivery))
	if err != nil {
		return residentOutcomeReceipt{}, err
	}
	var receipt residentOutcomeReceipt
	if err = json.Unmarshal(raw, &receipt); err != nil {
		return receipt, err
	}
	if receipt.Delivery != delivery || receipt.Digest != digest || receipt.Sequence == 0 || receipt.URLID <= 0 {
		return receipt, errors.New("resident outcome replay changed payload or corrupt receipt")
	}
	return receipt, nil
}
func (s *ResidentFrontier) applyResidentOutcome(ctx context.Context, response message.FetcherResponse) (receipt residentOutcomeReceipt, err error) {
	if err = s.healthError(); err != nil {
		return
	}
	owner, actor, err := s.owner(response.URI)
	if err != nil {
		return receipt, err
	}
	// Hash the original delivery, including excluded/retryable input, before
	// deriving policy behavior. No headers, error text or body are stored here.
	input, err := json.Marshal(response)
	if err != nil {
		return receipt, err
	}
	digest := fmtDigest(sha256.Sum256(input))
	delivery := outcomeDelivery(response)
	// Sibling deliveries and new reservations can advance the same origin
	// after preparation. Reprepare only a confirmed pre-commit conflict; never
	// replay an HTTP request or retry an uncertain durable write for this case.
	for {
		if err := ctx.Err(); err != nil {
			return receipt, err
		}
		err = s.policy.GuardMany([]string{response.URI, response.EffectiveURI}, func() error {
			var e error
			receipt, e = s.readOutcome(ctx, owner.Shard, delivery, digest)
			if e == nil {
				return nil
			}
			if !errors.Is(e, ErrNotFound) {
				return e
			}
			current, e := actor.CurrentRequestSettled(ctx, response.URI)
			if errors.Is(e, ErrNotFound) {
				// Completion can settle between the first receipt lookup and the RAM query.
				receipt, e = s.readOutcome(ctx, owner.Shard, delivery, digest)
				if errors.Is(e, ErrNotFound) {
					receipt = residentOutcomeReceipt{}
					return nil
				}
				return e
			}
			if e != nil {
				return e
			}
			c := current.Record.Candidate
			if c.State == "retry_wait" || c.Terminal != 0 || c.Request.RequestID != response.RequestID || c.Request.FrontierGeneration != response.FrontierGeneration || c.Request.Attempt != response.Attempt || c.Request.BetterTraversalThan(response.FetcherRequest) {
				// A concurrent accepted delivery may already have entered retry_wait.
				receipt, e = s.readOutcome(ctx, owner.Shard, delivery, digest)
				if errors.Is(e, ErrNotFound) {
					receipt = residentOutcomeReceipt{}
					return nil
				}
				return e
			}
			if c.State != "reserved" && c.State != "dispatched" && !(c.State == "pending" && response.FailureClass == "excluded") {
				return nil
			}
			row, e := candidateMetadata(current.Record)
			if e != nil {
				return e
			}
			origin, e := actor.OriginStatusSettled(ctx, row.Origin)
			if e != nil {
				return e
			}
			now := s.now()
			retryable := response.Retryable && response.FailureClass != "excluded"
			retry := false
			if p := s.params.Retry; p != nil {
				if retryable && response.FailureClass != "storage" {
					origin.Failures++
					if origin.Failures >= p.FailureThreshold {
						delay := backoffDuration(p.HostCooldown.Value(), p.HostCooldownMax.Value(), origin.Failures-p.FailureThreshold)
						origin.CoolUntil = now.Add(delay).UnixNano()
					}
				} else if response.Success {
					origin.Failures = 0
					origin.CoolUntil = 0
				}
				if retryable && c.Request.Attempt < p.Limit {
					delay := backoffDuration(p.Base.Value(), p.Maximum.Value(), c.Request.Attempt)
					// Saturate untrusted Retry-After before conversion to duration.
					if response.RetryAfterMS > delay.Milliseconds() {
						maximum := int64((1<<63 - 1) / int64(time.Millisecond))
						delay = time.Duration(min(response.RetryAfterMS, maximum)) * time.Millisecond
					}
					deadline := now.Add(delay).UnixNano()
					if deadline <= now.UnixNano() {
						return errors.New("retry deadline exceeds supported clock range")
					}
					c.State = "retry_wait"
					c.NextAttempt = deadline
					c.LastFailure = response.FailureClass
					retry = true
				}
			}
			receipt = residentOutcomeReceipt{Delivery: delivery, Digest: digest, URLID: current.Record.ID, Host: c.Request.Host, Terminal: !retry, RecordRepeated: !retry}
			if !retry {
				c.Terminal = now.UnixNano()
				c.State = "completed"
				if response.FailureClass == "excluded" {
					c.State = "excluded"
					c.ExclusionPolicy = s.exclusionPolicy()
				} else if !response.Success || response.HTTPCode >= 400 {
					c.State = "failed"
				}
			}
			current.Record.Candidate = c
			row, e = CandidatePending(current.Record)
			if e != nil {
				return e
			}
			state := residentMetadataState(c)
			origin.Origin, origin.Site = row.Origin, row.Site
			origin.ExpectedRevision = origin.Revision
			o := origin.ResidentOriginChange
			change := ResidentChange{Row: row, State: state, ExpectedRevision: &current.Revision, Origin: &o, Outcome: &receipt}
			var committed func()
			if !retry {
				committed = func() { s.releaseCapacity(row.Site); s.epoch.Add(1) }
			}
			_, e = actor.applyRevisionCommitted(ctx, "outcome/"+delivery, []ResidentChange{change}, nil, committed)
			if e != nil {
				var uncertain *residentDurabilityError
				if errors.As(e, &uncertain) {
					s.failure.CompareAndSwap(nil, &workerStorageFailure{err: e})
				}
				return e
			}
			receipt, e = s.readOutcome(ctx, owner.Shard, delivery, digest)
			return e
		})
		if !errors.Is(err, ErrReadChanged) {
			return receipt, err
		}
		if observer := s.lab.observer.Load(); observer != nil {
			observer.Counter("resident_outcome_reprepared", 1)
		}
	}
}
