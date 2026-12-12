package frontiercodec

import (
	"context"
	"errors"
	"log"
	"sync"
)

type evidenceGroupResult struct {
	blocked bool
	err     error
}
type evidenceGroupRequest struct {
	ctx      context.Context
	prepared preparedNativeEvidence
	result   chan evidenceGroupResult
}
type evidenceGroupLane struct {
	mu      sync.Mutex
	running bool
	pending []*evidenceGroupRequest
}

// Coalesce only already-waiting observations with similar structural keys.
// There is no timer. Independent lanes can prepare and commit concurrently;
// the existing exact evidence guards still arbitrate overlapping families.
// This is an internal synchronous group-commit path, not a worker queue.
func (d *Detector) coalescePreparedEvidence(ctx context.Context, p preparedNativeEvidence) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key := uint64(p.owner.Shard)
	if len(p.profile.Structure) > 0 {
		key = p.profile.Structure[0]
	} else if p.observation != nil && len(p.observation.Signature) > 0 {
		key = p.observation.Signature[0]
	}
	lane := &d.evidenceGroups[key%uint64(len(d.evidenceGroups))]
	req := &evidenceGroupRequest{ctx: ctx, prepared: p, result: make(chan evidenceGroupResult, 1)}
	lane.mu.Lock()
	if len(lane.pending) >= 64 {
		lane.mu.Unlock()
		results, err := d.accumulatePreparedEvidence(ctx, []preparedNativeEvidence{p})
		if err != nil {
			return false, err
		}
		return results[0], nil
	}
	lane.pending = append(lane.pending, req)
	if !lane.running {
		lane.running = true
		go d.drainEvidenceGroups(lane)
	}
	lane.mu.Unlock()
	// Wait even after cancellation: once durable intent is published, the
	// existing protocol must finish before the owning worker can shut down.
	result := <-req.result
	return result.blocked, result.err
}

func (d *Detector) drainEvidenceGroups(lane *evidenceGroupLane) {
	for {
		lane.mu.Lock()
		if len(lane.pending) == 0 {
			lane.running = false
			lane.mu.Unlock()
			return
		}
		n := min(4, len(lane.pending))
		batch := append([]*evidenceGroupRequest(nil), lane.pending[:n]...)
		clear(lane.pending[:n])
		lane.pending = lane.pending[n:]
		lane.mu.Unlock()
		active := batch[:0]
		for _, req := range batch {
			if err := req.ctx.Err(); err != nil {
				req.result <- evidenceGroupResult{err: err}
			} else {
				active = append(active, req)
			}
		}
		if len(active) == 0 {
			continue
		}
		prepared := make([]preparedNativeEvidence, len(active))
		for i, req := range active {
			prepared[i] = req.prepared
		}
		results, err := d.accumulatePreparedEvidence(active[0].ctx, prepared)
		if err != nil && len(active) > 1 && !d.lab.fenced.Load() {
			size := errors.Is(err, ErrCheckedMutationLimit) || errors.Is(err, ErrCheckedOperationSize)
			if observer := d.lab.observer.Load(); observer != nil {
				observer.Counter("publication_analysis_group_fallbacks", 1)
				if size {
					observer.Counter("publication_analysis_size_fallbacks", 1)
				} else if errors.Is(err, ErrReadChanged) {
					observer.Counter("publication_analysis_conflict_fallbacks", 1)
				}
			}
			d.groupFallbackOnce.Do(func() {
				if size {
					log.Printf("native evidence group fallback: records=%d %v", len(active), err)
				} else {
					class := "other"
					if errors.Is(err, ErrReadChanged) {
						class = "read_changed"
					} else if errors.Is(err, ErrStaleOwner) {
						class = "stale_owner"
					} else if errors.Is(err, context.Canceled) {
						class = "cancelled"
					} else if errors.Is(err, context.DeadlineExceeded) {
						class = "deadline"
					}
					log.Printf("native evidence group fallback: records=%d class=%s", len(active), class)
				}
			})
			// Preparation/size/policy failures have published no intent. Process
			// independently so one rejected delivery cannot suppress its peers.
			for _, req := range active {
				values, singleErr := d.accumulatePreparedEvidence(req.ctx, []preparedNativeEvidence{req.prepared})
				result := evidenceGroupResult{err: singleErr}
				if singleErr == nil {
					result.blocked = values[0]
				}
				req.result <- result
			}
			continue
		}
		for i, req := range active {
			result := evidenceGroupResult{err: err}
			if err == nil {
				result.blocked = results[i]
			}
			req.result <- result
		}
	}
}
