package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// mutate owns one shard. The helper is shared with bounded publication batches.
func (s *WorkerStore) mutate(ctx context.Context, raw string, build workerMutation, checks ...func() error) (*CandidateRecord, error) {
	if err := s.HealthError(); err != nil {
		return nil, err
	}
	uri, err := frontiermodel.Normalize(raw, "")
	if err != nil {
		return nil, err
	}
	owner, err := s.lab.routeCapturedSite(site.Key(uri))
	if err != nil {
		return nil, err
	}
	var result *CandidateRecord
	err = s.policy.Guard(uri, func() error {
		return s.withURLMutation(owner, []string{uri}, func(e Engine) error {
			if err := s.HealthError(); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			buffer := newBufferedEngine(e)
			committed := false
			defer func() {
				if !committed {
					clear(s.lab.shards[owner.Shard].idRanges)
				}
			}()
			var err error
			result, err = s.prepareMutation(ctx, uri, owner, buffer, build)
			if err != nil {
				return err
			}
			refs := []string{uri}
			if result != nil {
				refs = append(refs, result.Candidate.Request.Origin, result.Candidate.Request.ScopeRoot)
			}
			if err = s.flushMutation(ctx, buffer, refs, checks...); err != nil {
				return err
			}
			committed = true
			return nil
		})
	})
	return result, err
}

func (s *WorkerStore) flushMutation(ctx context.Context, b *bufferedEngine, refs []string, checks ...func() error) error {
	if len(b.writes) == 0 {
		for _, check := range checks {
			if err := check(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := s.HealthError(); err != nil {
		return err
	}
	err := s.policy.GuardMany(refs, func() error {
		for _, check := range checks {
			if err := check(); err != nil {
				return err
			}
		}
		return b.Flush(ctx)
	})
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, protection.ErrBlocked) && !errors.Is(err, protection.ErrChanged) && !errors.Is(err, errPreparedEvidenceChanged) {
		s.storageFailure.CompareAndSwap(nil, &workerStorageFailure{err: err})
	}
	return err
}

type workerMutation func(Owner, *bufferedEngine, *CandidateRecord, int64) (*CandidateRecord, error)

// prepareMutation assembles a single row inside an already owned shard batch.
// Nothing may acknowledge its result until the outer synchronous flush succeeds.
func (s *WorkerStore) prepareMutation(ctx context.Context, uri string, owner Owner, buffer *bufferedEngine, build workerMutation) (*CandidateRecord, error) {
	id, _, err := lookupIdentity(ctx, buffer, uri)
	if err != nil {
		return nil, err
	}
	var before *CandidateRecord
	beforeDigest := ""
	var previous Pending
	if id != 0 {
		previous, err = LoadPending(ctx, buffer, id)
		if err == nil {
			record, err := CandidateFromPending(previous)
			if err != nil {
				return nil, err
			}
			before = &record
			beforeDigest, err = CandidateDigest(record)
			if err != nil {
				return nil, err
			}
			before.Candidate, err = s.protectedCandidateSources(before.Candidate)
			if err != nil {
				return nil, err
			}
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	after, err := build(owner, buffer, before, id)
	if err != nil {
		return nil, err
	}
	changed := after != nil
	if after != nil && before != nil {
		digest, err := CandidateDigest(*after)
		if err != nil {
			return nil, err
		}
		changed = digest != beforeDigest
	}
	if changed {
		if err = updateDispatchedIndex(ctx, buffer, before, after); err != nil {
			return nil, err
		}
		if err = updateActiveIndex(ctx, buffer, before, after); err != nil {
			return nil, err
		}
		if after.Candidate.Request.URI != uri {
			return nil, errors.New("candidate mutation changed canonical URL")
		}
		row, err := CandidatePending(*after)
		if err != nil {
			return nil, err
		}
		counts, err := readNativeCounts(ctx, buffer)
		if err != nil {
			return nil, err
		}
		beforeActive := counts.Active
		if before != nil {
			if after.ID != before.ID {
				return nil, errors.New("candidate mutation changed stable ID")
			}
			if err = counts.add(previous, -1); err != nil {
				return nil, err
			}
		}
		if err = counts.add(row, 1); err != nil {
			return nil, err
		}
		if err = adjustSiteCount(ctx, buffer, row.Site, counts.Active-beforeActive); err != nil {
			return nil, err
		}
		if err = (HotCold{buffer}).Apply(ctx, []Pending{row}); err != nil {
			return nil, err
		}
		rawCounts, err := json.Marshal(counts)
		if err != nil {
			return nil, err
		}
		if err = buffer.Commit(ctx, []Mutation{{Record: Record{[]byte("native/counts"), rawCounts}}}); err != nil {
			return nil, err
		}
	}

	return after, nil
}

// Use identical source filtering during preparation and authoritative mutation.
func (s *WorkerStore) protectedCandidateSources(c frontier.Candidate) (frontier.Candidate, error) {
	for _, ref := range []*string{&c.Request.Origin, &c.Request.ScopeRoot} {
		if *ref == "" {
			continue
		}
		if err := s.policy.Check(*ref); errors.Is(err, protection.ErrBlocked) {
			*ref = ""
			c.NormalPinned = true
			c.Repeated = false
		} else if err != nil {
			return c, err
		}
	}
	return c, nil
}
