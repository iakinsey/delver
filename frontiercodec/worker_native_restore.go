package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// Native restoration prepares cross-shard classification before owning a URL
// writer. Trap flags themselves are checked in the URL owner's transaction.
func (s *WorkerStore) drainParkedNative(ctx context.Context, limit int) error {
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
		var rows []Record
		var cursor []byte
		var snapshots []CandidateRecord
		var inputs []frontier.EvidenceInput
		err := s.lab.WithReadView(ctx, owner, func(r Reader) error {
			counts, err := readNativeCounts(ctx, r)
			if err != nil || counts.Parked == 0 {
				return err
			}
			cursor, err = r.Get(ctx, []byte("native/park-cursor"))
			if errors.Is(err, ErrNotFound) {
				cursor = nil
			} else if err != nil {
				return err
			}
			prefix := []byte("native/parked/")
			if len(cursor) > 0 && (!bytes.HasPrefix(cursor, prefix) || len(cursor) != len(prefix)+16) {
				return errors.New("invalid parked cursor")
			}
			rows, err = r.Scan(ctx, prefix, cursor, budget)
			if err != nil {
				return err
			}
			blocked := map[string]bool{}
			for _, entry := range rows {
				var h Head
				if err = json.Unmarshal(entry.Value, &h); err != nil {
					return err
				}
				excluded, known := blocked[h.Site]
				if !known {
					excluded, err = nativeTrapExcluded(ctx, r, site.HTTPURL(h.Site))
					if err != nil {
						return err
					}
					blocked[h.Site] = excluded
				}
				if excluded {
					continue
				}
				pending, err := LoadPending(ctx, r, h.ID)
				if err != nil {
					return err
				}
				record, err := CandidateFromPending(pending)
				if err != nil {
					return err
				}
				if record.Candidate.State != "trap_parked" || record.Candidate.Terminal != 0 {
					return errors.New("parked index disagrees with primary")
				}
				if err = s.policy.Check(record.Candidate.Request.URI); errors.Is(err, protection.ErrBlocked) {
					continue
				} else if err != nil {
					return err
				}
				c, err := s.protectedCandidateSources(record.Candidate)
				if err != nil {
					return err
				}
				snapshots = append(snapshots, record)
				inputs = append(inputs, frontier.EvidenceInput{Candidate: c, Incoming: c.Request.Origin})
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(rows) == 0 && len(cursor) == 0 {
			continue
		}
		err = s.detector.WithEvidenceCandidates(ctx, inputs, func(classified []frontier.Candidate) error {
			acquired := int64(0)
			committed := false
			defer func() {
				if !committed {
					s.active.Add(-acquired)
				}
			}()
			uris := make([]string, len(snapshots))
			for i, row := range snapshots {
				uris[i] = row.Candidate.Request.URI
			}
			return s.withURLMutation(owner, uris, func(e Engine) error {
				b := newBufferedEngine(e)
				actual, err := b.Get(ctx, []byte("native/park-cursor"))
				if errors.Is(err, ErrNotFound) {
					actual = nil
				} else if err != nil {
					return err
				}
				if !bytes.Equal(cursor, actual) {
					return errPreparedEvidenceChanged
				}
				refs := []string{}
				for i, expected := range snapshots {
					pending, err := LoadPending(ctx, b, expected.ID)
					if errors.Is(err, ErrNotFound) {
						continue
					} else if err != nil {
						return err
					}
					current, err := CandidateFromPending(pending)
					if err != nil {
						return err
					}
					want, err := CandidateDigest(expected)
					if err != nil {
						return err
					}
					got, err := CandidateDigest(current)
					if err != nil {
						return err
					}
					if want != got {
						continue
					}
					c := current.Candidate
					excluded, err := nativeTrapExcluded(ctx, b, c.Request.URI)
					if err != nil {
						return err
					}
					if excluded {
						continue
					}
					if err = s.policy.Check(c.Request.URI); errors.Is(err, protection.ErrBlocked) {
						continue
					} else if err != nil {
						return err
					}
					n, err := readSiteCount(ctx, b, site.Key(c.Request.URI))
					if err != nil {
						return err
					}
					if n >= int64(s.params.MaxPendingPerOrigin) || !s.ticket() {
						continue
					}
					acquired++
					after, err := s.prepareMutation(ctx, c.Request.URI, owner, b, func(_ Owner, b *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
						next := current.Candidate
						next.NormalPinned, next.Repeated, next.Origins = classified[i].NormalPinned, classified[i].Repeated, classified[i].Origins
						next.State = "pending"
						if err := b.Commit(ctx, []Mutation{{Record: Record{Key: parkedKey(current.Candidate, current.ID)}, Delete: true}}); err != nil {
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
		})
		if errors.Is(err, errPreparedEvidenceChanged) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}
