package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

func reservedKey(c frontier.Candidate, id int64) []byte {
	return append(append([]byte("native/reserved/"), number(uint64(c.Sequence))...), number(uint64(id))...)
}

func (s *WorkerStore) Reserve(ctx context.Context, hint frontier.Candidate) (frontier.Candidate, error) {

	if s.evidence != nil && s.detector == nil {
		blocked, err := s.evidenceTrapExcluded(ctx, hint.Request.URI)
		if err != nil {
			return hint, err
		}
		if blocked {
			return hint, frontier.ErrTrapExcluded
		}
	}
	result, err := s.mutate(ctx, hint.Request.URI, s.reserveMutation(ctx))
	if err != nil {
		return hint, err
	}
	if result == nil {
		return hint, errors.New("reservation produced no state")
	}
	return result.Candidate, nil
}

func (s *WorkerStore) Published(delivered frontier.Candidate) error {
	_, err := s.mutate(context.Background(), delivered.Request.URI, s.publishedMutation(context.Background(), delivered))
	if errors.Is(err, protection.ErrBlocked) {
		return nil
	}
	return err
}

func (s *WorkerStore) reserveMutation(ctx context.Context) workerMutation {
	return func(_ Owner, b *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
		if current == nil || current.Candidate.State != "pending" && current.Candidate.State != "reserved" {
			return nil, frontier.ErrStaleCandidate
		}
		c := current.Candidate
		if s.detector != nil {
			blocked, err := nativeTrapExcluded(ctx, b, c.Request.URI)
			if err != nil {
				return nil, err
			}
			if blocked {
				return nil, frontier.ErrTrapExcluded
			}
		}
		if c.State == "reserved" {
			copy := *current
			return &copy, nil
		}
		if current.TrapExcluded {
			return nil, frontier.ErrTrapExcluded
		}
		u, err := url.Parse(c.Request.URI)
		if err != nil {
			return nil, err
		}
		origin := u.Scheme + "://" + u.Host
		if raw, err := b.Get(ctx, delayKey(origin)); err == nil {
			var delay originDelay
			if err = json.Unmarshal(raw, &delay); err != nil {
				return nil, err
			}
			if delay.Origin != origin {
				return nil, errors.New("origin identity hash collision")
			}
			if delay.Until > s.now().UnixNano() {
				return nil, frontier.ErrCooling
			}
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		// The existing broker and HTTP gates remain authoritative. The directory
		// remembers the configured frontier pacing without scanning this origin.
		delay := time.Duration(s.params.OriginDelay)
		if p := s.params.Retry; p != nil {
			var failures int
			if raw, err := b.Get(ctx, append([]byte("native/failures/"), originID(origin)...)); err == nil {
				if err = json.Unmarshal(raw, &failures); err != nil {
					return nil, err
				}
			} else if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			if failures >= p.FailureThreshold {
				delay = p.ProbeInterval.Value()
			}
		}
		if delay > 0 {
			if err = (HotCold{b}).DelayOrigin(ctx, origin, s.now().Add(delay).UnixNano()); err != nil {
				return nil, err
			}
		}
		if err := incrementNative(ctx, b, "native/dispatched"); err != nil {
			return nil, err
		}
		c.State = "reserved"
		head, err := json.Marshal(Head{ID: current.ID, Origin: origin, Site: site.Key(c.Request.URI), Order: number(uint64(c.Sequence))})
		if err != nil {
			return nil, err
		}
		if err = b.Commit(ctx, []Mutation{{Record: Record{reservedKey(c, current.ID), head}}}); err != nil {
			return nil, err
		}
		return &CandidateRecord{ID: current.ID, Candidate: c}, nil
	}
}

func (s *WorkerStore) publishedMutation(ctx context.Context, delivered frontier.Candidate) workerMutation {
	return func(_ Owner, b *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
		if current == nil {
			return nil, nil
		}
		c := current.Candidate
		if c.State != "reserved" || c.Request.RequestID != delivered.Request.RequestID || c.Request.Attempt != delivered.Request.Attempt || c.Request.BetterTraversalThan(delivered.Request) {
			return nil, nil
		}
		if err := b.Commit(ctx, []Mutation{{Record: Record{Key: reservedKey(c, current.ID)}, Delete: true}}); err != nil {
			return nil, err
		}
		if c.Request.Attempt == 0 && s.params.RepeatedPages != nil && s.params.RepeatedPages.Mode != "off" {
			if err := incrementNative(ctx, b, "native/repeated-dispatch-step"); err != nil {
				return nil, err
			}
		}
		c.State = "dispatched"
		return &CandidateRecord{ID: current.ID, Candidate: c}, nil
	}

}
