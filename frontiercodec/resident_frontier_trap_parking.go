package frontiercodec

import (
	"context"
	"errors"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

func (s *ResidentFrontier) ParkOriginTraps(ctx context.Context, rows []frontier.Candidate) error {
	return s.ParkTraps(ctx, rows)
}
func (s *ResidentFrontier) ParkTraps(ctx context.Context, rows []frontier.Candidate) error {
	if len(rows) > 128 {
		return errorsLimit
	}
	if len(rows) == 0 {
		return nil
	}
	if s.detector == nil {
		return errors.New("trap evidence owner required")
	}
	groups := make([][]frontier.Candidate, len(s.actors))
	for _, c := range rows {
		owner, _, err := s.owner(c.Request.URI)
		if err != nil {
			return err
		}
		groups[owner.Shard] = append(groups[owner.Shard], c)
	}
	for shard, group := range groups {
		for len(group) > 0 {
			batch := group[:min(residentMaxChange, len(group))]
			group = group[len(batch):]
			err := s.parkTrapBatch(ctx, shard, batch)
			if errors.Is(err, ErrReadChanged) {
				continue
			}
			if errors.Is(err, protection.ErrBlocked) {
				// Restricted-site cleanup cannot delay parking unrelated trap records.
				for _, c := range batch {
					if err = s.parkTrapBatch(ctx, shard, []frontier.Candidate{c}); err != nil && !errors.Is(err, protection.ErrBlocked) {
						return err
					}
				}
			} else if err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *ResidentFrontier) parkTrapBatch(ctx context.Context, shard int, hints []frontier.Candidate) error {
	actor := s.actors[shard]
	var changes []ResidentChange
	var parked []frontier.Candidate
	seen := map[string]bool{}
	for _, hint := range hints {
		if seen[hint.Request.URI] {
			continue
		}
		seen[hint.Request.URI] = true
		current, err := actor.CurrentRequest(ctx, hint.Request.URI)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrReadChanged) {
			continue
		}
		if err != nil {
			return err
		}
		c := current.Record.Candidate
		if c.State != "pending" || c.Request.RequestID != hint.Request.RequestID || c.Request.FrontierGeneration != hint.Request.FrontierGeneration || c.Request.BetterTraversalThan(hint.Request) {
			continue
		}
		current.Record.TrapExcluded = true
		row, err := CandidatePending(current.Record)
		if err != nil {
			return err
		}
		changes = append(changes, ResidentChange{Row: row, State: "pending", ExpectedRevision: &current.Revision})
		parked = append(parked, c)
	}
	if len(changes) == 0 {
		return nil
	}
	return s.detector.readWithApply(ctx, func(tx *evidenceTransaction) error {
		for _, c := range parked {
			key := site.Key(c.Request.URI)
			if err := tx.Exists([]byte("trap/allow/" + key)); err == nil {
				return ErrReadChanged
			} else if err != frontier.ErrEvidenceMissing {
				return err
			}
			if err := tx.Exists([]byte("trap/blocked/" + key)); err != nil {
				if err == frontier.ErrEvidenceMissing {
					return ErrReadChanged
				}
				return err
			}
		}
		return nil
	}, func() error {
		_, err := actor.applyRevisionCommitted(ctx, residentOperation("trap-park", parked), changes, nil, func() {
			for _, c := range parked {
				s.releaseCapacity(site.Key(c.Request.URI))
			}
			s.epoch.Add(1)
		})
		if errors.Is(err, ErrReadChanged) {
			return nil
		}
		var uncertain *residentDurabilityError
		if errors.As(err, &uncertain) {
			s.failure.CompareAndSwap(nil, &workerStorageFailure{err: err})
		}
		return err
	})
}
