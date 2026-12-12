package originfrontier

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/protection"
	"time"
)

// ReadyOrigins walks only the active-origin directory. Retained terminal rows
// and the number of URLs behind an origin do not determine this read's cost.
func (s *OriginStore) ReadyOrigins(ctx context.Context, after string, limit int) ([]string, error) {
	if limit < 1 || limit > 128 {
		return nil, errors.New("invalid origin directory page")
	}
	if err := ownsPhysical(ctx, s.read, s.token); err != nil {
		return nil, err
	}
	rows, err := s.read.QueryContext(ctx, "SELECT origin FROM origins WHERE pending>0 AND not_before=0 AND origin>? ORDER BY origin LIMIT ?", after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var origin string
		if err := rows.Scan(&origin); err != nil {
			return nil, err
		}
		out = append(out, origin)
	}
	return out, rows.Err()
}
func (q *ReadyQueue) Health() string {
	if f := q.failure.Load(); f != nil {
		return f.err.Error()
	}
	return ""
}
func (q *ReadyQueue) refill() {
	defer close(q.refillDone)
	if len(q.options.Stores) == 0 {
		return
	}
	cursors := make([]string, len(q.owners))
	failures := make([]error, len(q.owners))
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-q.stop:
			return
		case <-tick.C:
		}
		if !q.started.Load() || q.paused.Load() {
			continue
		}

		for node, store := range q.options.Stores {
			room := q.owners[node].call(context.Background(), readyCommand{kind: "room"})
			if room.err != nil {
				return
			}
			if room.added < min(128, max(1, q.owners[node].limit/4)) && q.ready.Load() > 0 {
				continue
			}
			started := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Millisecond)

			var promotionFailure error
			promotionSlots := room.added
			if q.ready.Load() == 0 {
				promotionSlots += int(room.counts["evictable"])
			}
			if q.options.ColdEvents && promotionSlots > 0 {
				at := time.Now()
				admitted, e := store.Promote(ctx, min(8, promotionSlots))
				if c := q.controller.Load(); c != nil {
					c.Measure("frontier_queue_promotion", time.Since(at))
				}
				if e != nil && !errors.Is(e, context.DeadlineExceeded) && !errors.Is(e, protection.ErrChanged) && !errors.Is(e, protection.ErrBlocked) {
					promotionFailure = e
				}
				if e == nil && len(admitted) > 0 {
					page := make([]StoredRequest, len(admitted))
					for i, w := range admitted {
						page[i].Work = w
					}
					if e = q.RestorePage(ctx, node, page); e != nil {
						promotionFailure = e
					}
				}
			}
			err := store.wakeReadyOrigins(ctx, time.Now())
			var origins []string
			if err == nil {
				origins, err = store.ReadyOrigins(ctx, cursors[node], 16)
			}

			if err == nil {
				desired := max(1, int(q.localHostLimit.Load()))
				if c := q.controller.Load(); c != nil {
					desired = min(desired, c.Effective())
				}
				desired = min(desired, max(1, q.owners[node].limit/2), 64)
				need := q.owners[node].call(ctx, readyCommand{kind: "need_origins", origins: origins, desired: desired})
				wanted := map[string]bool{}
				for _, origin := range need.origins {
					wanted[origin] = true
				}
				if need.err != nil {
					err = need.err
				}
				processed, budget := 0, 128

				for _, origin := range origins {
					if budget <= 0 {
						break
					}
					processed++
					cursors[node] = origin
					if !wanted[origin] {
						continue
					}
					if e := q.options.Policy.CheckOrigin(origin); e != nil {
						if errors.Is(e, protection.ErrBlocked) {
							continue
						}
						err = e
						break
					}
					// This is a rebuildable cache, not an origin's total pending budget.
					pageSize := min(desired*2, q.owners[node].limit, budget)
					rows, e := store.ReadyPage(ctx, origin, q.options.Strategy, pageSize)
					budget -= len(rows)
					if e != nil {
						err = e
						break
					}
					if e = q.RestorePage(ctx, node, rows); e != nil {
						err = e
						break
					}
				}
				if len(origins) < 16 && processed == len(origins) {
					cursors[node] = ""
				}
			}
			cancel()
			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_queue_refill", time.Since(started))
				if errors.Is(err, context.DeadlineExceeded) {
					c.Counter("frontier_queue_refill_timeouts", 1)
				}
			}
			if promotionFailure != nil {
				err = promotionFailure
			}
			if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) && !errors.Is(err, protection.ErrBlocked) && !errors.Is(err, protection.ErrChanged) {
				failures[node] = err
			} else if err == nil {
				failures[node] = nil
			}
		}
		var failure error
		for _, err := range failures {
			if err != nil {
				failure = err
				break
			}
		}
		if failure != nil {
			q.failure.Store(&readyFailure{err: failure})
		} else {
			q.failure.Store(nil)
		}
	}
}
