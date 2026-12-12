package frontiercodec

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/url"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/site"
)

func parkedKey(c frontier.Candidate, id int64) []byte {
	return append(append([]byte("native/parked/"), number(uint64(c.Sequence))...), number(uint64(id))...)
}

// A trapped origin head represents potentially many URLs. Park a bounded
// origin-local prefix together rather than repeatedly visiting only that head.
// URL records, traversal metadata and identities remain available for restoration.
func (s *WorkerStore) ParkOriginTraps(ctx context.Context, hints []frontier.Candidate) error {
	if len(hints) == 0 {
		return ctx.Err()
	}
	if s.evidence == nil {
		return errors.New("trap evidence owner unavailable")
	}
	budget := 128
	seenOrigins := map[string]bool{}
	for _, hint := range hints {
		if budget == 0 {
			break
		}
		u, err := url.Parse(hint.Request.URI)
		if err != nil {
			return err
		}
		origin := u.Scheme + "://" + u.Host
		if seenOrigins[origin] {
			continue
		}
		seenOrigins[origin] = true
		blocked, err := s.evidenceTrapExcluded(ctx, hint.Request.URI)
		if err != nil {
			return err
		}
		if !blocked {
			continue
		}
		owner, err := s.lab.routeCapturedSite(site.Key(hint.Request.URI))
		if err != nil {
			return err
		}
		released := int64(0)
		err = s.withURLMutation(owner, []string{hint.Request.URI}, func(e Engine) error {
			b := newBufferedEngine(e)
			if s.detector != nil {
				excluded, err := nativeTrapExcluded(ctx, b, hint.Request.URI)
				if err != nil {
					return err
				}
				if !excluded {
					return nil
				}
			}
			var rows []Pending
			ids := map[int64]bool{}
			// Include the delivered reserved hint even though it is no longer in the
			// pending directory. All other candidates come from this origin only.
			id, _, err := lookupIdentity(ctx, b, hint.Request.URI)
			if err != nil {
				return err
			}
			if id != 0 {
				p, err := LoadPending(ctx, b, id)
				if err == nil {
					rows = append(rows, p)
					ids[id] = true
				} else if !errors.Is(err, ErrNotFound) {
					return err
				}
			}
			for class := 0; class < 4 && len(rows) < budget; class++ {
				stream := byte('b')
				if class >= 2 {
					stream = 't'
				}
				prefix := append(append(append([]byte("pending/"), originID(origin)...), byte(class)), stream)
				entries, err := b.Scan(ctx, prefix, nil, budget)
				if err != nil {
					return err
				}
				for _, entry := range entries {
					if len(rows) >= budget {
						break
					}
					if len(entry.Value) != 8 {
						return errors.New("invalid origin pending reference")
					}
					id := int64(binary.BigEndian.Uint64(entry.Value))
					if ids[id] {
						continue
					}
					ids[id] = true
					row, err := LoadPending(ctx, b, id)
					if err != nil {
						return err
					}
					rows = append(rows, row)
				}
			}
			var refs []string
			for _, row := range rows {
				record, err := CandidateFromPending(row)
				if err != nil {
					return err
				}
				c := record.Candidate
				if c.Terminal != 0 || (c.State != "pending" && c.State != "reserved") {
					continue
				}
				child := newBufferedEngine(b)
				result, err := s.prepareMutation(ctx, c.Request.URI, owner, child, func(_ Owner, b *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
					if current == nil {
						return nil, nil
					}
					next := current.Candidate
					if next.Terminal != 0 || (next.State != "pending" && next.State != "reserved") {
						return nil, nil
					}
					if next.State == "reserved" {
						if err := b.Commit(ctx, []Mutation{{Record: Record{Key: reservedKey(next, current.ID)}, Delete: true}}); err != nil {
							return nil, err
						}
					}
					next.State = "trap_parked"
					raw, err := json.Marshal(Head{ID: current.ID, Origin: origin, Site: row.Site, Order: number(uint64(next.Sequence))})
					if err != nil {
						return nil, err
					}
					if err = b.Commit(ctx, []Mutation{{Record: Record{parkedKey(next, current.ID), raw}}}); err != nil {
						return nil, err
					}
					return &CandidateRecord{ID: current.ID, Candidate: next}, nil
				})
				if err != nil {
					return err
				}
				if result == nil {
					continue
				}
				if err = child.Flush(ctx); err != nil {
					return err
				}
				refs = append(refs, c.Request.URI)
				released++
			}
			return s.flushMutation(ctx, b, refs)
		})
		if err != nil {
			return err
		}
		s.active.Add(-released)
		budget -= int(released)
	}
	return ctx.Err()
}
