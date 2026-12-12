package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestStagedSourcesAreBoundedAndDeliveryLocal(t *testing.T) {
	calls := 0
	resolve := func(ctx context.Context, raw string) (int64, bool, error) {
		calls++
		return int64(calls), calls%2 == 0, nil
	}
	first := cachedStageSources(resolve)
	ctx := context.Background()
	for i := 0; i < 128; i++ {
		id, repeated, err := first(ctx, "https://source.test/")
		if id != 1 || repeated || err != nil {
			t.Fatal(id, repeated, err)
		}
	}
	if calls != 1 {
		t.Fatal("same source decoded repeatedly", calls)
	}
	next := cachedStageSources(resolve)
	id, repeated, err := next(ctx, "https://source.test/")
	if id != 2 || !repeated || err != nil {
		t.Fatal("next chunk retained stale evidence", id, repeated, err)
	}
	// Arbitrary callers cannot grow a delivery-local cache beyond its chunk.
	for i := 0; i < 129; i++ {
		_, _, _ = first(ctx, fmt.Sprint(i))
	}
	previous := calls
	_, _, _ = first(ctx, "128")
	if calls != previous+1 {
		t.Fatal("cache exceeded bound")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err = first(cancelCtx, "https://source.test/"); !errors.Is(err, context.Canceled) {
		t.Fatal("cached value hid cancellation", err)
	}
}

func TestStagedSourcesDoNotCacheReadFailures(t *testing.T) {
	calls := 0
	resolve := cachedStageSources(func(context.Context, string) (int64, bool, error) {
		calls++
		if calls == 1 {
			return 0, false, errors.New("read failed")
		}
		return 7, true, nil
	})
	if _, _, err := resolve(context.Background(), "source"); err == nil {
		t.Fatal("missing read failure")
	}
	id, repeated, err := resolve(context.Background(), "source")
	if id != 7 || !repeated || err != nil || calls != 2 {
		t.Fatal(id, repeated, err, calls)
	}
}
