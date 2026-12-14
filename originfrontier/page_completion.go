package originfrontier

import (
	"context"
	"errors"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

// HasUnexcludedWork is an optional completion query, not an admission query.
// The caller first settles delivery workers. It examines active origin heads,
// never retained URL history, and keeps delayed unexcluded work outstanding.
// Excluded pages remain durable and become runnable again after restoration.
func (q *PagedQueue) HasUnexcludedWork(ctx context.Context) (bool, error) {
	started := time.Now()
	defer func() {
		if controller := q.controller.Load(); controller != nil {
			controller.Measure("frontier_completion_check", time.Since(started))
		}
	}()
	if q.pageClosing.Load() {
		return true, ErrClosed
	}
	for _, backend := range q.backends {
		native, ok := backend.(*SpinePageBackend)
		if !ok {
			return true, errors.New("native completion requires owned origin heads")
		}
		pending, err := q.hasUnexcludedShardWork(ctx, native.Store)
		if err != nil || pending {
			return pending, err
		}
	}
	return false, ctx.Err()
}

func (q *PagedQueue) hasUnexcludedShardWork(ctx context.Context, store *SpineStore) (bool, error) {
	view, err := store.acquireSpineView(true)
	if err != nil {
		return true, err
	}
	defer view.reader.release()
	if view.Frozen {
		return true, ErrFenced
	}
	if view.RoutingRecords > 0 {
		return true, nil
	}
	checked := map[string]bool{}
	iter := view.Origins.Root().Iterator()
	for {
		_, raw, ok := iter.Next()
		if !ok {
			return false, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return true, err
		}
		origin := raw.(spineOrigin)
		if _, ok := spineOriginHead(origin, BreadthFirst, -1, view.PatternEnabled); !ok {
			continue
		}
		if checked[origin.Site] {
			continue
		}
		checked[origin.Site] = true
		if err := q.options.Policy.Check(site.HTTPURL(origin.Site)); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return true, err
		}
		blocked, err := store.trapSiteBlockedAt(view, origin.Site)
		if err != nil || !blocked {
			return true, err
		}
	}
}
