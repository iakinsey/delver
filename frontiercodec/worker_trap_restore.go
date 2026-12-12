package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

func (s *WorkerStore) RestoreTrap(ctx context.Context, raw string) error {
	if s.detector != nil {
		key := site.Key(raw)
		if key == "" {
			return errors.New("site required")
		}
		owner, err := s.lab.routeCapturedSite(key)
		if err != nil {
			return err
		}
		changes := []Mutation{
			{Record: Record{Key: []byte("trap/blocked/" + key)}, Delete: true},
			{Record: Record{[]byte("trap/allow/" + key), []byte("true")}},
			{Record: Record{Key: []byte("native/park-cursor")}, Delete: true},
		}
		return s.policy.Guard(site.HTTPURL(key), func() error {
			unlock := s.lab.lockScopedEvidence(checkedOperation{Parts: []ShardOperation{{Owner: owner, Mutations: changes}}})
			defer unlock()
			return s.lab.withPhysicalOwner(owner, func(e Engine) error {
				if _, err := e.Get(ctx, []byte("trap/allow/"+key)); err == nil {
					return nil
				} else if !errors.Is(err, ErrNotFound) {
					return err
				}
				if _, err := e.Get(ctx, []byte("trap/blocked/"+key)); err != nil {
					if errors.Is(err, ErrNotFound) {
						return errors.New("trap exclusion not found")
					}
					return err
				}
				return e.Commit(ctx, changes)
			})
		})
	}
	if s.evidence == nil {
		return errors.New("trap evidence owner unavailable")
	}
	if err := s.evidence.RestoreTrap(ctx, raw); err != nil {
		return err
	}
	s.evidence.EnableEvidenceOwner()
	return nil
}

func (s *WorkerStore) DrainParked(ctx context.Context, limit int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if limit < 1 {
		return errorsLimit
	}
	limit = min(limit, 128)
	if s.detector != nil {
		return s.drainParkedNative(ctx, limit)
	}
	owners := s.owners()
	first := int(s.parkNext.Add(1)-1) % len(owners)
	for turn := range owners {
		owner := owners[(first+turn)%len(owners)]
		budget := limit / len(owners)
		if turn < limit%len(owners) {
			budget++
		}
		if budget == 0 {
			continue
		}
		acquired := int64(0)
		err := s.lab.WithURLMutation(owner, func(e Engine) error {
			committed := false
			defer func() {
				if !committed {
					s.active.Add(-acquired)
				}
			}()
			b := newBufferedEngine(e)
			counts, err := readNativeCounts(ctx, b)
			if err != nil {
				return err
			}
			if counts.Parked == 0 {
				return nil
			}
			prefix := []byte("native/parked/")
			cursor, err := b.Get(ctx, []byte("native/park-cursor"))
			if errors.Is(err, ErrNotFound) {
				cursor = nil
			} else if err != nil {
				return err
			}
			if len(cursor) > 0 && (!bytes.HasPrefix(cursor, prefix) || len(cursor) != len(prefix)+16) {
				return errors.New("invalid parked cursor")
			}
			rows, err := b.Scan(ctx, prefix, cursor, budget)
			if err != nil {
				return err
			}
			blockedSites := map[string]bool{}
			var refs []string
			for _, entry := range rows {
				var h Head
				if err = json.Unmarshal(entry.Value, &h); err != nil {
					return err
				}
				current, err := LoadPending(ctx, b, h.ID)
				if err != nil {
					return err
				}
				record, err := CandidateFromPending(current)
				if err != nil {
					return err
				}
				c := record.Candidate
				if c.State != "trap_parked" || c.Terminal != 0 {
					return errors.New("parked index disagrees with primary")
				}
				key := site.Key(c.Request.URI)
				blocked, known := blockedSites[key]
				if !known && s.evidence != nil {
					blocked, err = s.evidenceTrapExcluded(ctx, c.Request.URI)
					if err != nil {
						return err
					}
					blockedSites[key] = blocked
				}
				if blocked {
					continue
				}
				if err = s.policy.Check(c.Request.URI); errors.Is(err, protection.ErrBlocked) {
					continue
				} else if err != nil {
					return err
				}
				n, err := readSiteCount(ctx, b, key)
				if err != nil {
					return err
				}
				if n >= int64(s.params.MaxPendingPerOrigin) {
					continue
				}
				if !s.ticket() {
					continue
				}
				acquired++
				after, err := s.prepareMutation(ctx, c.Request.URI, owner, b, func(_ Owner, b *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
					next := current.Candidate
					if s.evidence != nil {
						var err error
						next, err = s.evidence.ClassifyEvidenceCandidate(ctx, next, next.Request.Origin)
						if err != nil {
							return nil, err
						}
					}
					next.State = "pending"
					if err := b.Commit(ctx, []Mutation{{Record: Record{Key: entry.Key}, Delete: true}}); err != nil {
						return nil, err
					}
					return &CandidateRecord{ID: current.ID, Candidate: next}, nil
				})
				if err != nil {
					return err
				}
				refs = append(refs, after.Candidate.Request.URI, after.Candidate.Request.Origin, after.Candidate.Request.ScopeRoot)
			}
			if len(rows) == budget {
				if err = b.Commit(ctx, []Mutation{{Record: Record{[]byte("native/park-cursor"), rows[len(rows)-1].Key}}}); err != nil {
					return err
				}
			} else if len(cursor) > 0 {
				if err = b.Commit(ctx, []Mutation{{Record: Record{Key: []byte("native/park-cursor")}, Delete: true}}); err != nil {
					return err
				}
			}
			if err = s.flushMutation(ctx, b, refs); err != nil {
				return err
			}
			committed = true
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
