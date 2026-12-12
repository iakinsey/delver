package frontiercodec

import (
	"context"
	"errors"
	"sync"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// publicationBatch returns only a synchronously committed prefix. Contiguous
// runs belonging to one physical owner share a commit; independent publishers
// retain independent shard writers. No queue acknowledgment crosses this call.
func (s *WorkerStore) publicationBatchSequential(ctx context.Context, rows []frontier.Candidate, reserve bool) ([]frontier.Candidate, error) {
	if len(rows) > 128 {
		return nil, errorsLimit
	}
	var out []frontier.Candidate
	for len(out) < len(rows) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if err := s.HealthError(); err != nil {
			return out, err
		}
		offset := len(out)
		uri, err := frontiermodel.Normalize(rows[offset].Request.URI, "")
		if err != nil {
			return out, err
		}
		owner, err := s.lab.routeCapturedSite(site.Key(uri))
		if err != nil {
			return out, err
		}
		end := offset + 1
		for end < len(rows) {
			next, e := s.lab.routeCapturedSite(site.Key(rows[end].Request.URI))
			if e != nil || next != owner {
				break
			}
			end++
		}
		var committed []frontier.Candidate
		var stopped error
		uris := make([]string, end-offset)
		for i, hint := range rows[offset:end] {
			uris[i] = hint.Request.URI
		}
		err = s.withURLMutation(owner, uris, func(e Engine) error {
			buffer := newBufferedEngine(e)
			var pending []frontier.Candidate
			var refs []string
			for _, hint := range rows[offset:end] {
				if err := ctx.Err(); err != nil {
					return err
				}
				uri, err := frontiermodel.Normalize(hint.Request.URI, "")
				if err != nil {
					return err
				}
				if err = s.policy.Check(uri); err != nil {
					if !reserve && errors.Is(err, protection.ErrBlocked) {
						pending = append(pending, hint)
						continue
					}
					stopped = err
					break
				}
				if reserve && s.evidence != nil && s.detector == nil {
					blocked, err := s.evidenceTrapExcluded(ctx, uri)
					if err != nil {
						return err
					}
					if blocked {
						stopped = frontier.ErrTrapExcluded
						break
					}
				}

				// A rejected row cannot leave half of its mutations in the committed prefix.
				child := newBufferedEngine(buffer)
				build := s.publishedMutation(ctx, hint)
				if reserve {
					build = s.reserveMutation(ctx)
				}
				result, err := s.prepareMutation(ctx, uri, owner, child, build)
				if err != nil {
					if errors.Is(err, frontier.ErrCooling) || errors.Is(err, frontier.ErrTrapExcluded) || errors.Is(err, frontier.ErrDispatchBudget) || errors.Is(err, frontier.ErrStaleCandidate) {
						stopped = err
						break
					}
					return err
				}
				if reserve && result == nil {
					return errors.New("reservation produced no state")
				}
				if err = child.Flush(ctx); err != nil {
					return err
				}
				refs = append(refs, uri)
				if result != nil {
					refs = append(refs, result.Candidate.Request.Origin, result.Candidate.Request.ScopeRoot)
					hint = result.Candidate
				}
				pending = append(pending, hint)
			}
			if err := s.flushMutation(ctx, buffer, refs); err != nil {
				return err
			}
			committed = pending
			return nil
		})
		if err != nil {
			return out, err
		}
		out = append(out, committed...)
		if stopped != nil {
			return out, stopped
		}
		if len(committed) == 0 {
			return out, errors.New("publication batch made no progress")
		}
	}
	return out, nil
}

// Independent physical owners commit concurrently. The public contract still
// reports only a committed input prefix. Later committed reservations remain in
// the durable recovery directory if an earlier shard fails; they are not lost
// or acknowledged into a queue by this method.
func (s *WorkerStore) publicationBatch(ctx context.Context, rows []frontier.Candidate, reserve bool) ([]frontier.Candidate, error) {
	if len(rows) > 128 {
		return nil, errorsLimit
	}
	owners := s.owners()
	type position struct {
		index     int
		candidate frontier.Candidate
	}
	groups := make([][]position, len(owners))
	for i, row := range rows {
		owner, err := s.lab.routeCapturedSite(site.Key(row.Request.URI))
		if err != nil {
			return nil, err
		}
		groups[owner.Shard] = append(groups[owner.Shard], position{i, row})
	}
	result := make([]frontier.Candidate, len(rows))
	confirmed := make([]bool, len(rows))
	failures := make([]error, len(rows))
	var wait sync.WaitGroup
	for _, group := range groups {
		if len(group) == 0 {
			continue
		}
		wait.Add(1)
		go func(group []position) {
			defer wait.Done()
			input := make([]frontier.Candidate, len(group))
			for i, p := range group {
				input[i] = p.candidate
			}
			done, err := s.publicationBatchSequential(ctx, input, reserve)
			for i, row := range done {
				p := group[i].index
				result[p] = row
				confirmed[p] = true
			}
			for _, p := range group[len(done):] {
				failures[p.index] = err
				if err == nil {
					failures[p.index] = errors.New("unconfirmed publication shard result")
				}
			}
		}(group)
	}
	wait.Wait()
	for i, ok := range confirmed {
		if !ok {
			return result[:i], failures[i]
		}
	}
	return result, nil
}

func (s *WorkerStore) ReserveBatch(ctx context.Context, rows []frontier.Candidate) ([]frontier.Candidate, error) {
	return s.publicationBatch(ctx, rows, true)
}
func (s *WorkerStore) PublishedBatch(ctx context.Context, rows []frontier.Candidate) (int, error) {
	done, err := s.publicationBatch(ctx, rows, false)
	return len(done), err
}
