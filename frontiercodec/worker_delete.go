package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/protection"
)

// deleteBlockedIdentity is a destination-local purge primitive. Cross-shard
// staged references must be sanitized before calling it. This is intentionally
// not advertised as a complete protection participant while that pass is absent.
// Blocking remains authoritative: ordinary mutations cannot recreate the row.
func (s *WorkerStore) deleteBlockedIdentity(ctx context.Context, owner Owner, id int64) error {
	var removed, active int64
	err := s.lab.WithURLMutation(owner, func(e Engine) error {
		buffer := newBufferedEngine(e)
		raw, err := buffer.Get(ctx, identity("url/", id))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var fixed coldIdentity
		if err = json.Unmarshal(raw, &fixed); err != nil {
			return err
		}
		if err = s.policy.Check(fixed.URI); !errors.Is(err, protection.ErrBlocked) {
			if err != nil {
				return err
			}
			return errors.New("purge requires enforced destination block")
		}
		row, err := LoadPending(ctx, buffer, id)
		if err == nil {
			before, err := CandidateFromPending(row)
			if err != nil {
				return err
			}
			counts, err := readNativeCounts(ctx, buffer)
			if err != nil {
				return err
			}
			previous := counts.Active
			if err = counts.add(row, -1); err != nil {
				return err
			}
			active = previous - counts.Active
			if err = adjustSiteCount(ctx, buffer, fixed.Site, -active); err != nil {
				return err
			}
			if err = updateActiveIndex(ctx, buffer, &before, nil); err != nil {
				return err
			}
			if err = updateDispatchedIndex(ctx, buffer, &before, nil); err != nil {
				return err
			}
			// Advancing the origin heads and removing its old ordered keys occurs in
			// the same batch as primary deletion, including when this was the head.
			row.Queued = false
			if err = (HotCold{buffer}).Apply(ctx, []Pending{row}); err != nil {
				return err
			}
			raw, err = json.Marshal(counts)
			if err != nil {
				return err
			}
			changes := []Mutation{
				{Record: Record{[]byte("native/counts"), raw}},
				{Record: Record{Key: identity("state/", id)}, Delete: true},
				{Record: Record{Key: reservedKey(before.Candidate, id)}, Delete: true},
			}
			changes = append(changes, Mutation{Record: Record{Key: parkedKey(before.Candidate, id)}, Delete: true})
			if before.Candidate.NextAttempt > 0 {
				changes = append(changes, Mutation{Record: Record{Key: retryStateKey(before.Candidate.NextAttempt, id)}, Delete: true})
			}
			if err = buffer.Commit(ctx, changes); err != nil {
				return err
			}
			removed = 1
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		lookup := exactKey(fixed.URI)
		raw, err = buffer.Get(ctx, lookup)
		if err != nil {
			return err
		}
		var ids []int64
		if err = json.Unmarshal(raw, &ids); err != nil {
			return err
		}
		kept := ids[:0]
		found := false
		for _, old := range ids {
			if old == id {
				found = true
				continue
			}
			kept = append(kept, old)
		}
		if !found {
			return errors.New("purged identity missing exact lookup")
		}
		changes := []Mutation{{Record: Record{Key: identity("url/", id)}, Delete: true}}
		if len(kept) == 0 {
			changes = append(changes, Mutation{Record: Record{Key: lookup}, Delete: true})
		} else {
			raw, err = json.Marshal(kept)
			if err != nil {
				return err
			}
			changes = append(changes, Mutation{Record: Record{lookup, raw}})
		}
		if err = buffer.Commit(ctx, changes); err != nil {
			return err
		}
		// A purge deliberately bypasses blocked-write Guard, never the block check
		// above. No URL bodies, observations, or replacement candidates are written.
		if err = buffer.Flush(ctx); err != nil {
			s.storageFailure.CompareAndSwap(nil, &workerStorageFailure{err: err})
			return err
		}
		return nil
	})
	if err == nil {
		s.active.Add(-active)
		s.retained.Add(-removed)
	}
	return err
}
