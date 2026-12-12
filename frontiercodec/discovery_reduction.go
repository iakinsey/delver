package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

// Resolve identity and retained state in one committed view. A neutral result
// is a completed read-only admission effect at that snapshot, not a reservation
// or permission to omit the original durable upstream receipt.
func (s *WorkerStore) discoveryTarget(ctx context.Context, r message.FetcherRequest) (ref IdentityRef, neutral bool, err error) {
	started := time.Now()
	defer s.measurePhase("native_stage_identity", started)
	u, err := url.Parse(r.URI)
	if err != nil {
		return ref, false, err
	}
	ref = IdentityRef{URI: r.URI, Origin: u.Scheme + "://" + u.Host, Site: site.Key(r.URI)}
	owner, err := s.lab.routeCapturedSite(ref.Site)
	if err != nil {
		return ref, false, err
	}
	err = s.lab.WithReadView(ctx, owner, func(reader Reader) error {
		var err error
		ref.ID, _, err = lookupIdentity(ctx, reader, r.URI)
		if err != nil || ref.ID == 0 {
			return err
		}
		raw, err := reader.Get(ctx, identity("state/", ref.ID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var pending Pending
		if err = json.Unmarshal(raw, &pending); err != nil {
			return err
		}
		if pending.ID != ref.ID {
			return errors.New("discovery state identity mismatch")
		}
		pending.URI, pending.Origin, pending.Site = ref.URI, ref.Origin, ref.Site
		record, err := CandidateFromPending(pending)
		if err != nil {
			return err
		}
		if record.TrapExcluded || !frontiermodel.StateNeutralDiscovery(record.Candidate, r, s.exclusionPolicy()) {
			return nil
		}
		for _, raw := range []string{record.Candidate.Request.Origin, record.Candidate.Request.ScopeRoot} {
			if raw == "" {
				continue
			}
			if err = s.policy.Check(raw); errors.Is(err, protection.ErrBlocked) {
				return nil
			} else if err != nil {
				return err
			}
		}
		neutral = true
		return ctx.Err()
	})
	return ref, neutral, err
}

// Identify already-durable unchanged effects in a bounded legacy staging pass.
// Source relationships were interned before its original receipt was committed;
// only the ordinary bitmap acknowledgment is still owed for these positions.
func (s *WorkerStore) neutralStagedDiscoveries(ctx context.Context, requests []message.FetcherRequest) ([]bool, error) {
	neutral := make([]bool, len(requests))
	var uris []string
	var positions []int
	for i, r := range requests {
		if err := s.policy.Check(r.URI); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return nil, err
		}
		_, ok, err := s.discoveryTarget(ctx, r)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		uris = append(uris, r.URI)
		positions = append(positions, i)
	}
	if len(positions) == 0 {
		return neutral, nil
	}
	if s.evidence == nil {
		for _, i := range positions {
			neutral[i] = true
		}
		return neutral, nil
	}
	blocked, err := s.evidenceTrapExclusions(ctx, uris)
	if err != nil {
		return nil, err
	}
	for j, i := range positions {
		neutral[i] = !blocked[j]
	}
	return neutral, nil
}
