package originfrontier

import (
	"context"
	"errors"
)

func (q *PagedQueue) originAdmissionOwner(work Work) (*SpineStore, error) {
	node := q.ownerIndex(work.Site)
	if node < 0 || node >= len(q.backends) {
		return nil, ErrFenced
	}
	native, ok := q.backends[node].(*SpinePageBackend)
	if !ok {
		return nil, errors.New("native origin admission requires native ownership")
	}
	return native.Store, nil
}
func (q *PagedQueue) nativeOriginReady(work Work) (bool, error) {
	store, err := q.originAdmissionOwner(work)
	if err != nil {
		return false, err
	}
	view := store.view.Load()
	if view.Frozen {
		return false, ErrFenced
	}
	value, found := view.Origins.Get([]byte(work.Origin))
	if !found {
		return true, nil
	}
	origin := value.(spineOrigin)
	now := store.clockNow().UnixNano()
	return origin.NotBefore <= now, nil
}
func (q *PagedQueue) claimNativeOriginProbe(ctx context.Context, work Work) (bool, error) {
	store, err := q.originAdmissionOwner(work)
	if err != nil {
		return false, err
	}
	return store.ClaimOriginProbe(ctx, work)
}
