package originfrontier

import (
	"context"
	"errors"

	"github.com/iakinsey/delver/protection"
)

// Block/cancellation is immediate in Policy. Queue cleanup removes durable
// metadata in bounded passes and invalidates resident heads. Purged leases keep
// their release callback until the worker ends; cleanup never releases a permit
// while its HTTP request is still unwinding.
func (q *ReadyQueue) PurgeMatching(ctx context.Context, match func(string) bool) error {
	if len(q.options.Stores) == 0 {
		return errors.New("volatile capture queue has no complete persistent cleanup")
	}
	for _, owner := range q.owners {
		if a := owner.call(ctx, readyCommand{kind: "clear_history"}); a.err != nil {
			return a.err
		}
	}
	for _, owner := range q.owners {
		var cursor uint64
		for {
			a := owner.call(ctx, readyCommand{kind: "purge_active", match: match, cursor: cursor})
			if a.err != nil {
				return a.err
			}
			cursor = a.cursor
			if a.done {
				break
			}
		}
	}
	for _, store := range q.options.Stores {
		var cursor int64
		for {
			next, scanned, done, err := store.CleanupAdmissionPage(ctx, cursor, match, true)
			if err != nil {
				return err
			}
			protection.CleanupScanned(ctx, int64(scanned))
			cursor = next
			if done {
				break
			}
		}
	}

	for i, store := range q.options.Stores {
		var cursor uint64
		for {
			page, err := store.CleanupPage(ctx, cursor, match, true)
			if err != nil {
				return err
			}
			answer := q.owners[i].call(ctx, readyCommand{kind: "purge_ids", ids: page.DeletedIDs, rows: page.RewrittenRows})
			if answer.err != nil {
				return answer.err
			}
			protection.CleanupScanned(ctx, int64(page.Scanned))
			cursor = page.Cursor
			if page.Done {
				break
			}
		}
	}
	q.signal()
	if q.options.CaptureDerived {
		return errors.New("queue cleanup finished; immutable input captures require separate cleanup")
	}
	return nil
}
func (q *ReadyQueue) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	if len(q.options.Stores) == 0 {
		return errors.New("volatile capture queue cleanup cannot be verified")
	}
	for _, store := range q.options.Stores {
		var cursor int64
		for {
			next, _, done, err := store.CleanupAdmissionPage(ctx, cursor, match, false)
			if err != nil {
				return err
			}
			cursor = next
			if done {
				break
			}
		}
	}

	for _, store := range q.options.Stores {
		var cursor uint64
		for {
			page, err := store.CleanupPage(ctx, cursor, match, false)
			if err != nil {
				return err
			}
			cursor = page.Cursor
			if page.Done {
				break
			}
		}
	}
	for _, owner := range q.owners {
		var cursor uint64
		for {
			a := owner.call(ctx, readyCommand{kind: "verify_active", match: match, cursor: cursor})
			if a.err != nil {
				return a.err
			}
			cursor = a.cursor
			if a.done {
				break
			}
		}
	}
	if q.options.CaptureDerived {
		return errors.New("input capture cleanup has not been verified")
	}
	return nil
}
