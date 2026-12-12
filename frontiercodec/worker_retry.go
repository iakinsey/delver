package frontiercodec

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/protection"
	"sync"
)

// DrainRetries bounds one maintenance phase globally. Physical shards perform
// independent synchronous batches concurrently; an origin wake never scans its
// queued URLs. It changes neither broker permits nor HTTP pacing limits.
func (s *WorkerStore) DrainRetries(ctx context.Context, limit int) error {
	if limit < 1 || limit > 128 {
		return errorsLimit
	}
	if err := s.HealthError(); err != nil {
		return err
	}
	s.lab.manifestMu.Lock()
	owners := append([]Owner(nil), s.lab.manifest.Owners...)
	s.lab.manifestMu.Unlock()
	var wait sync.WaitGroup
	errorsByShard := make([]error, len(owners))
	for shard, owner := range owners {
		budget := limit / len(owners)
		if shard < limit%len(owners) {
			budget++
		}
		if budget == 0 {
			continue
		}
		wait.Add(1)
		go func(shard int, owner Owner, budget int) {
			defer wait.Done()
			errorsByShard[shard] = s.lab.WithURLMutation(owner, func(e Engine) error {
				buffer := newBufferedEngine(e)
				dueRows, err := buffer.Scan(ctx, []byte("origin-due/"), nil, min(7, budget))
				if err != nil {
					return err
				}
				var wakeRefs []string
				for _, row := range dueRows {
					var delay originDelay
					if err = json.Unmarshal(row.Value, &delay); err != nil {
						return err
					}
					if delay.Until > s.now().UnixNano() {
						break
					}
					if err = s.policy.Check(delay.Origin + "/"); errors.Is(err, protection.ErrBlocked) {
						if err = buffer.Commit(ctx, []Mutation{{Record: Record{Key: row.Key}, Delete: true}}); err != nil {
							return err
						}
						continue
					} else if err != nil {
						return err
					}
					wakeRefs = append(wakeRefs, delay.Origin+"/")
					if err = (HotCold{buffer}).DelayOrigin(ctx, delay.Origin, 0); err != nil {
						return err
					}
				}
				prefix := []byte("native/retry/")
				cursor, err := buffer.Get(ctx, []byte("native/retry-cursor"))
				if errors.Is(err, ErrNotFound) {
					cursor = nil
				} else if err != nil {
					return err
				}
				rows, err := buffer.Scan(ctx, prefix, cursor, budget)
				if err != nil {
					return err
				}
				counts, err := readNativeCounts(ctx, buffer)
				if err != nil {
					return err
				}
				var updates []Pending
				refs := wakeRefs
				var last []byte
				for _, entry := range rows {
					if len(entry.Key) != len(prefix)+16 {
						return errors.New("invalid retry seek key")
					}
					due := int64(binary.BigEndian.Uint64(entry.Key[len(prefix):]))
					if due > s.now().UnixNano() {
						break
					}
					last = entry.Key
					id := int64(binary.BigEndian.Uint64(entry.Key[len(prefix)+8:]))
					old, err := LoadPending(ctx, buffer, id)
					if err != nil {
						return err
					}
					record, err := CandidateFromPending(old)
					if err != nil {
						return err
					}
					c := record.Candidate
					if err = s.policy.Check(c.Request.URI); err != nil {
						if errors.Is(err, protection.ErrBlocked) {
							continue
						}
						return err
					}
					if c.State == "retry_wait" && c.NextAttempt == due {
						c.State = "pending"
						c.NextAttempt = 0
						c.Request.Attempt++
						c.Request.RequestID = s.newID()
						c.Request.FrontierGeneration = s.newID()
						before := record
						record.Candidate = c
						if err = updateActiveIndex(ctx, buffer, &before, &record); err != nil {
							return err
						}
						row, err := CandidatePending(record)
						if err != nil {
							return err
						}
						if err = counts.add(old, -1); err != nil {
							return err
						}
						if err = counts.add(row, 1); err != nil {
							return err
						}
						updates = append(updates, row)
						refs = append(refs, c.Request.URI, c.Request.Origin, c.Request.ScopeRoot)
					}
					if err = buffer.Commit(ctx, []Mutation{{Record: Record{Key: entry.Key}, Delete: true}}); err != nil {
						return err
					}
				}
				if last != nil && len(rows) == budget {
					if err = buffer.Commit(ctx, []Mutation{{Record: Record{[]byte("native/retry-cursor"), last}}}); err != nil {
						return err
					}
				} else if len(cursor) > 0 {
					if err = buffer.Commit(ctx, []Mutation{{Record: Record{Key: []byte("native/retry-cursor")}, Delete: true}}); err != nil {
						return err
					}
				}
				if len(updates) > 0 {
					if err = (HotCold{buffer}).Apply(ctx, updates); err != nil {
						return err
					}
					raw, err := json.Marshal(counts)
					if err != nil {
						return err
					}
					if err = buffer.Commit(ctx, []Mutation{{Record: Record{[]byte("native/counts"), raw}}}); err != nil {
						return err
					}
				}
				if len(buffer.writes) == 0 {
					return nil
				}
				return s.policy.GuardMany(refs, func() error { return buffer.Flush(ctx) })
			})
		}(shard, owner, budget)
	}
	wait.Wait()
	return errors.Join(errorsByShard...)
}
