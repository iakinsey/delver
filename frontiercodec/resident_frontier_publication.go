package frontiercodec

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

func (s *ResidentFrontier) Reserve(ctx context.Context, hint frontier.Candidate) (frontier.Candidate, error) {
	rows, err := s.ReserveBatch(ctx, []frontier.Candidate{hint})
	if len(rows) > 0 {
		return rows[0], err
	}
	return hint, err
}
func (s *ResidentFrontier) Published(delivered frontier.Candidate) error {
	_, err := s.PublishedBatch(context.Background(), []frontier.Candidate{delivered})
	return err
}
func (s *ResidentFrontier) ReserveBatch(ctx context.Context, rows []frontier.Candidate) ([]frontier.Candidate, error) {
	return s.publicationBatch(ctx, rows, true)
}
func (s *ResidentFrontier) PublishedBatch(ctx context.Context, rows []frontier.Candidate) (int, error) {
	done, err := s.publicationBatch(ctx, rows, false)
	if errors.Is(err, protection.ErrBlocked) {
		// A newly blocked destination cannot hold unrelated durable queue
		// acknowledgments hostage. Suppression leaves its removal to cleanup.
		for len(done) < len(rows) {
			if err := ctx.Err(); err != nil {
				return len(done), err
			}
			row := rows[len(done)]
			owner, _, err := s.owner(row.Request.URI)
			if err != nil {
				return len(done), err
			}
			_, err = s.publishOwned(ctx, owner.Shard, []frontier.Candidate{row}, false)
			if err != nil && !errors.Is(err, protection.ErrBlocked) {
				return len(done), err
			}
			done = append(done, row)
		}
		return len(done), nil
	}
	return len(done), err
}

// Each physical owner commits independently. The worker sees only a committed
// input prefix; a later reservation committed on another shard is recovered by
// its existing reservation stream if an earlier shard fails.
func (s *ResidentFrontier) publicationBatch(ctx context.Context, rows []frontier.Candidate, reserve bool) ([]frontier.Candidate, error) {
	if len(rows) > 128 {
		return nil, errorsLimit
	}
	if err := s.healthError(); err != nil {
		return nil, err
	}
	type work struct {
		index int
		row   frontier.Candidate
	}
	groups := make([][]work, len(s.actors))
	for i, row := range rows {
		owner, _, err := s.owner(row.Request.URI)
		if err != nil {
			return nil, err
		}
		groups[owner.Shard] = append(groups[owner.Shard], work{i, row})
	}
	results := make([]frontier.Candidate, len(rows))
	confirmed := make([]bool, len(rows))
	failures := make([]error, len(rows))
	var wait sync.WaitGroup
	for shard, group := range groups {
		if len(group) == 0 {
			continue
		}
		wait.Add(1)
		go func(shard int, group []work) {
			defer wait.Done()
			input := make([]frontier.Candidate, len(group))
			for i, w := range group {
				input[i] = w.row
			}
			done, err := s.publishOwned(ctx, shard, input, reserve)
			for i, row := range done {
				p := group[i].index
				results[p] = row
				confirmed[p] = true
			}
			for _, w := range group[len(done):] {
				failures[w.index] = err
				if err == nil {
					failures[w.index] = errors.New("unconfirmed owner publication")
				}
			}
		}(shard, group)
	}
	wait.Wait()
	for i, ok := range confirmed {
		if !ok {
			return results[:i], failures[i]
		}
	}
	return results, nil
}
func (s *ResidentFrontier) publishOwned(ctx context.Context, shard int, rows []frontier.Candidate, reserve bool) ([]frontier.Candidate, error) {
	actor := s.actors[shard]
	var out []frontier.Candidate
	for len(out) < len(rows) {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		end := min(len(rows), len(out)+residentMaxChange)
		input := rows[len(out):end]
		var changes []ResidentChange
		var prepared []frontier.Candidate
		origins := map[string]ResidentOriginStatus{}
		var stopped error
		for _, hint := range input {
			uri, err := frontiermodel.Normalize(hint.Request.URI, "")
			if err != nil {
				return out, err
			}
			var current ResidentCurrent
			if reserve {
				current, err = actor.CurrentRequest(ctx, uri)
			} else {
				current, err = actor.CurrentRequestSettled(ctx, uri)
			}
			if err != nil {
				if !reserve && (errors.Is(err, ErrNotFound) || errors.Is(err, protection.ErrBlocked)) {
					prepared = append(prepared, hint)
					continue
				}
				if errors.Is(err, ErrReadChanged) || errors.Is(err, ErrNotFound) {
					stopped = frontier.ErrStaleCandidate
					break
				}
				return out, err
			}
			record := current.Record
			c := record.Candidate
			if reserve {
				if record.TrapExcluded {
					stopped = frontier.ErrTrapExcluded
					break
				}
				if c.State != "pending" && c.State != "reserved" {
					stopped = frontier.ErrStaleCandidate
					break
				}
				if c.State == "reserved" {
					prepared = append(prepared, c)
					continue
				}
				row, err := candidateMetadata(record)
				if err != nil {
					return out, err
				}
				status, ok := origins[row.Origin]
				if !ok {
					status, err = actor.OriginStatus(ctx, row.Origin)
					if err != nil {
						if errors.Is(err, ErrReadChanged) {
							stopped = frontier.ErrStaleCandidate
							break
						}
						return out, err
					}
				}
				now := s.now()
				if status.Until() > now.UnixNano() {
					stopped = frontier.ErrCooling
					break
				}
				delay := time.Duration(s.params.OriginDelay)
				if policy := s.params.Retry; policy != nil && status.Failures >= policy.FailureThreshold {
					delay = policy.ProbeInterval.Value()
				}
				status.Origin = row.Origin
				status.Site = row.Site
				status.PaceUntil = now.Add(delay).UnixNano()
				status.ExpectedRevision = status.Revision
				origins[row.Origin] = status
				c.State = "reserved"
				record.Candidate = c
				row, err = CandidatePending(record)
				if err != nil {
					return out, err
				}
				origin := status.ResidentOriginChange
				changes = append(changes, ResidentChange{Row: row, State: "reserved", ExpectedRevision: &current.Revision, Origin: &origin})
			} else {
				// Completion may precede publication acknowledgment. Old generations and
				// better paths cannot be reverted to dispatched by a delayed queue ack.
				if c.State != "reserved" || c.Request.RequestID != hint.Request.RequestID || c.Request.FrontierGeneration != hint.Request.FrontierGeneration || c.Request.Attempt != hint.Request.Attempt || c.Request.BetterTraversalThan(hint.Request) {
					prepared = append(prepared, hint)
					continue
				}
				c.State = "dispatched"
				record.Candidate = c
				row, err := CandidatePending(record)
				if err != nil {
					return out, err
				}
				changes = append(changes, ResidentChange{Row: row, State: "dispatched", ExpectedRevision: &current.Revision})
			}
			prepared = append(prepared, c)
		}
		commit := func() error {
			if len(changes) == 0 {
				return nil
			}
			kind := "publish"
			if reserve {
				kind = "reserve"
			}
			_, err := actor.ApplyRevision(ctx, residentOperation(kind, prepared), changes)
			return err
		}
		if s.detector != nil && reserve && len(changes) > 0 {
			uris := make([]string, len(changes))
			for i, c := range changes {
				uris[i] = c.Row.URI
			}
			// Hold existing detector read fences through the owner commit. This is
			// evidence validation, not a second scheduler or a legacy Store bridge.
			err := s.detector.readWithApply(ctx, func(tx *evidenceTransaction) error {
				for _, uri := range uris {
					key := site.Key(uri)
					if err := tx.Exists([]byte("trap/allow/" + key)); err == nil {
						continue
					} else if err != frontier.ErrEvidenceMissing {
						return err
					}
					if err := tx.Exists([]byte("trap/blocked/" + key)); err == nil {
						return frontier.ErrTrapExcluded
					} else if err != frontier.ErrEvidenceMissing {
						return err
					}
				}
				return nil
			}, commit)
			if err != nil {
				if errors.Is(err, ErrReadChanged) {
					err = frontier.ErrStaleCandidate
				}
				return out, err
			}
		} else if err := commit(); err != nil {
			if errors.Is(err, ErrReadChanged) {
				err = frontier.ErrStaleCandidate
			}
			return out, err
		}
		out = append(out, prepared...)
		if stopped != nil {
			return out, stopped
		}
		if len(prepared) == 0 {
			return out, errors.New("publication made no progress")
		}
	}
	return out, nil
}
