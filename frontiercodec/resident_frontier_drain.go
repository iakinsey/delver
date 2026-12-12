package frontiercodec

import (
	"context"
	"errors"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

// Discovery maintenance uses explicit routing jobs and URL-owned mailboxes.
// Admission visits at most128 positions; visited owners also receive bounded
// source-routing and acknowledgment passes. No retained chunk prefix is scanned.
func (s *ResidentFrontier) DrainDiscovery(ctx context.Context, limit int) (int, error) {
	if limit < 1 {
		return 0, errorsLimit
	}
	limit = min(128, limit)
	if err := s.healthError(); err != nil {
		return 0, err
	}
	done, examined := 0, 0
	first := int(s.next.Add(1)-1) % len(s.actors)
	for turn := range s.actors {
		if examined >= limit {
			break
		}
		shard := (first + turn) % len(s.actors)
		if err := ctx.Err(); err != nil {
			return done, err
		}
		// Bound source-acknowledgment work independently; receipts remain durable if
		// cancellation interrupts a pass after source commit and before outbox removal.
		if _, err := s.mailboxes[shard].FlushAcknowledgments(ctx, 1); err != nil {
			return done, err
		}
		routed, err := s.routeDiscoveryPart(ctx, shard)
		if err != nil && !errors.Is(err, ErrReadChanged) {
			return done, err
		}
		examined += max(1, routed)
		if examined >= limit {
			break
		}
		mailbox := s.mailboxes[shard]
		if err = mailbox.Reconcile(ctx); err != nil {
			return done, err
		}
		epoch := s.epoch.Add(1)
		deferred := map[int64]bool{}
		parkedOrigins := map[string]bool{}
		// A cursor can move past an unadmittable new URL to a retained duplicate on
		// the same origin. No discovery is dropped and no traversal turn is consumed.
		for visited := 0; visited < limit && examined < limit; visited++ {
			hints, err := mailbox.Peek(epoch, 1, func(origin string) bool { return !parkedOrigins[origin] })
			if err != nil {
				return done, err
			}
			if len(hints) == 0 {
				break
			}
			hint := hints[0]
			if deferred[hint.ID] {
				parkedOrigins[hint.Origin] = true
				continue
			}
			plan, _, err := mailbox.PrepareConsumption(ctx, hint, min(32, limit-examined))
			if err != nil {
				examined++
				deferred[hint.ID] = true
				if errors.Is(err, ErrNotFound) || errors.Is(err, ErrReadChanged) || errors.Is(err, protection.ErrBlocked) || errors.Is(err, protection.ErrChanged) {
					if e := mailbox.Defer(ctx, hint); e != nil && !errors.Is(e, ErrReadChanged) && !errors.Is(e, ErrNotFound) && !errors.Is(e, protection.ErrBlocked) {
						return done, e
					}
					continue
				}
				return done, err
			}
			requests := make([]message.FetcherRequest, len(plan.events))
			for i, event := range plan.events {
				requests[i] = event.Request
			}
			examined += len(requests)
			n, err := s.admitRequests(ctx, requests, plan, hint.ID)
			if err == nil {
				done += n
				continue
			}
			deferred[hint.ID] = true
			if errors.Is(err, frontier.ErrCapacity) || errors.Is(err, frontier.ErrTrapExcluded) || errors.Is(err, frontier.ErrRejected) || errors.Is(err, ErrReadChanged) || errors.Is(err, protection.ErrChanged) || errors.Is(err, protection.ErrBlocked) {
				if e := mailbox.Defer(ctx, hint); e != nil && !errors.Is(e, ErrReadChanged) && !errors.Is(e, ErrNotFound) && !errors.Is(e, protection.ErrBlocked) {
					return done, e
				}
				continue
			}
			return done, err
		}
	}
	return done, nil
}
