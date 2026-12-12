package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

type outcomeReceipt struct {
	URLID          int64  `json:"url_id,omitempty"`
	Digest         string `json:"digest"`
	RecordRepeated bool   `json:"record_repeated"`
	Terminal       bool   `json:"terminal"`
	Host           string `json:"host"`
}

func backoffDuration(base, maximum time.Duration, n int) time.Duration {
	value := base
	for i := 0; i < n && value < maximum; i++ {
		if value > maximum/2 {
			return maximum
		}
		value *= 2
	}
	if value > maximum {
		return maximum
	}
	return value
}

func retryStateKey(at int64, id int64) []byte {
	return append(append([]byte("native/retry/"), number(uint64(at))...), number(uint64(id))...)
}

func (s *WorkerStore) applyOutcome(ctx context.Context, r message.FetcherResponse) (outcomeReceipt, error) {
	started := time.Now()
	defer func() { s.measurePhase("native_outcome_apply", started) }()
	if r.FailureClass == "excluded" {
		r.Retryable = false
	}
	identity, err := json.Marshal(struct {
		URI                   string
		RequestID, Generation string
		Attempt               int
		Depth, Hops           int
	}{r.URI, string(r.RequestID), string(r.FrontierGeneration), r.Attempt, r.Depth, r.Hops})
	if err != nil {
		return outcomeReceipt{}, err
	}
	id := sha256.Sum256(identity)
	key := append([]byte("native/outcome/"), id[:]...)
	input, err := json.Marshal(r)
	if err != nil {
		return outcomeReceipt{}, err
	}
	digest := fmtDigest(sha256.Sum256(input))
	var receipt outcomeReceipt
	released := false
	err = s.policy.GuardMany([]string{r.URI, r.EffectiveURI}, func() error {
		_, mutationErr := s.mutate(ctx, r.URI, func(_ Owner, b *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
			if raw, err := b.Get(ctx, key); err == nil {
				if err = json.Unmarshal(raw, &receipt); err != nil {
					return nil, err
				}
				if receipt.Digest != digest {
					return nil, errors.New("outcome replay changed payload")
				}
				return nil, nil
			} else if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			receipt = outcomeReceipt{Digest: digest}
			writeReceipt := func() error {
				raw, err := json.Marshal(receipt)
				if err != nil {
					return err
				}
				return b.Commit(ctx, []Mutation{{Record: Record{key, raw}}})
			}
			if current == nil {
				return nil, writeReceipt()
			}
			receipt.URLID = current.ID
			c := current.Candidate
			if c.State == "retry_wait" || c.Terminal != 0 || c.Request.RequestID != r.RequestID || c.Request.BetterTraversalThan(r.FetcherRequest) {
				return nil, writeReceipt()
			}
			receipt.Host = c.Request.Host
			if c.State == "reserved" {
				if err := b.Commit(ctx, []Mutation{{Record: Record{Key: reservedKey(c, current.ID)}, Delete: true}}); err != nil {
					return nil, err
				}
			}
			u, err := url.Parse(c.Request.URI)
			if err != nil {
				return nil, err
			}
			origin := u.Scheme + "://" + u.Host
			if p := s.params.Retry; p != nil {
				failureKey := append([]byte("native/failures/"), originID(origin)...)
				if r.Retryable {
					failures := 0
					if raw, err := b.Get(ctx, failureKey); err == nil {
						if err = json.Unmarshal(raw, &failures); err != nil {
							return nil, err
						}
					} else if !errors.Is(err, ErrNotFound) {
						return nil, err
					}
					failures++
					raw, err := json.Marshal(failures)
					if err != nil {
						return nil, err
					}
					if err = b.Commit(ctx, []Mutation{{Record: Record{failureKey, raw}}}); err != nil {
						return nil, err
					}
					if failures >= p.FailureThreshold {
						delay := backoffDuration(p.HostCooldown.Value(), p.HostCooldownMax.Value(), failures-p.FailureThreshold)
						if err = (HotCold{b}).DelayOrigin(ctx, origin, s.now().Add(delay).UnixNano()); err != nil {
							return nil, err
						}
					}
				} else if r.Success {
					if err = b.Commit(ctx, []Mutation{{Record: Record{Key: failureKey}, Delete: true}}); err != nil {
						return nil, err
					}
					if err = (HotCold{b}).DelayOrigin(ctx, origin, 0); err != nil {
						return nil, err
					}
				}
				if r.Retryable && c.Request.Attempt < p.Limit {
					delay := backoffDuration(p.Base.Value(), p.Maximum.Value(), c.Request.Attempt)
					if r.RetryAfterMS > delay.Milliseconds() {
						delay = time.Duration(r.RetryAfterMS) * time.Millisecond
					}
					if err := incrementNative(ctx, b, "native/retries-scheduled"); err != nil {
						return nil, err
					}
					c.State = "retry_wait"
					c.NextAttempt = s.now().Add(delay).UnixNano()
					c.LastFailure = r.FailureClass
					raw, err := json.Marshal(Head{ID: current.ID, Origin: origin, Site: site.Key(c.Request.URI), Order: number(uint64(c.NextAttempt))})
					if err != nil {
						return nil, err
					}
					if err = b.Commit(ctx, []Mutation{{Record: Record{retryStateKey(c.NextAttempt, current.ID), raw}}}); err != nil {
						return nil, err
					}
					if err = writeReceipt(); err != nil {
						return nil, err
					}
					return &CandidateRecord{ID: current.ID, Candidate: c}, nil
				}
			}
			c.Terminal = s.now().UnixNano()
			c.State = "completed"
			if r.FailureClass == "excluded" {
				c.State = "excluded"
				c.ExclusionPolicy = s.exclusionPolicy()
			} else if !r.Success || r.HTTPCode >= 400 {
				c.State = "failed"
			}
			receipt.RecordRepeated = true
			receipt.Terminal = true
			if err = writeReceipt(); err != nil {
				return nil, err
			}
			released = true
			return &CandidateRecord{ID: current.ID, Candidate: c}, nil
		})
		return mutationErr
	})
	if err != nil {
		return receipt, err
	}
	if released {
		s.active.Add(-1)
	}
	return receipt, nil
}

func outcomeDelivery(r message.FetcherResponse) string {
	raw, _ := json.Marshal(struct {
		URI, RequestID, Generation string
		Attempt                    int
		Depth, Hops                int
	}{r.URI, string(r.RequestID), string(r.FrontierGeneration), r.Attempt, r.Depth, r.Hops})
	return fmtDigest(sha256.Sum256(raw))
}

func (s *WorkerStore) Outcome(r message.FetcherResponse) error {
	receipt, err := s.applyOutcome(context.Background(), r)
	if err != nil {
		return err
	}
	if receipt.Terminal && s.evidence != nil {
		return s.projectOutcomeMetadata(context.Background(), r, receipt.Host)
	}
	return nil
}

func (s *WorkerStore) AccumulateAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs) (bool, error) {
	receipt, err := s.applyOutcome(ctx, c.FetcherResponse)
	if err != nil {
		return false, err
	}
	if s.evidence == nil {
		return false, nil
	}
	if receipt.Terminal {
		if err = s.projectOutcomeMetadata(ctx, c.FetcherResponse, receipt.Host); err != nil {
			return false, err
		}
	}
	// Queue output IDs can survive a better traversal path. Match evidence
	// ownership to the fetch-path identity already used by outcome receipts.
	evidenceID := id + "\x00" + outcomeDelivery(c.FetcherResponse)
	if s.detector != nil {
		return s.detector.AccumulateEvidence(ctx, evidenceID, c, links, receipt.RecordRepeated)
	}
	return s.evidence.AccumulateEvidence(ctx, evidenceID, c, links, receipt.RecordRepeated)
}

func (s *WorkerStore) projectOutcomeMetadata(ctx context.Context, r message.FetcherResponse, host string) error {
	started := time.Now()
	defer func() { s.measurePhase("native_outcome_projection", started) }()
	return s.evidence.RecordOutcomeMetadata(ctx, outcomeDelivery(r), r, host)
}
