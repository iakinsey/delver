package originfrontier

import (
	"context"
	"errors"
	"testing"
)

func TestInvalidatedResidentPageCannotBeRestoredByAnOlderRead(t *testing.T) {
	ctx := context.Background()
	q, sources := parallelRoutingQueue(t)
	host := routingSiteForOwner(t, q, 0)
	w := Work{URL: "http://" + host + "/page", Origin: "http://" + host, Site: host, Repeated: true}
	pages, err := sources[0].Append(ctx, "generation-fixture", []Work{w})
	if err != nil || len(pages) != 1 {
		t.Fatal(err)
	}
	frame, err := sources[0].Frame(ctx, pages[0].Sequence)
	if err != nil {
		t.Fatal(err)
	}
	w, err = pageWork(frame, 0, q.options.Layout.Shards[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	old := q.owners[0].call(ctx, readyCommand{kind: "room"})
	if old.err != nil {
		t.Fatal(old.err)
	}
	if answer := q.owners[0].call(ctx, readyCommand{kind: "invalidate_pending"}); answer.err != nil {
		t.Fatal(answer.err)
	}
	stale := readyCommand{kind: "restore_event", context: ctx, rows: []StoredRequest{{Work: w}}, cacheEpoch: old.cacheEpoch, checkCacheEpoch: true}
	if answer := q.owners[0].call(ctx, stale); !errors.Is(answer.err, errReadyCacheChanged) || answer.added != 0 {
		t.Fatal("stale page read repopulated an invalidated cache", answer.err, answer.added)
	}
	stats := q.owners[0].call(ctx, readyCommand{kind: "stats"})
	if stats.err != nil || stats.counts["pending"] != 0 {
		t.Fatal("stale restore changed resident state", stats.err, stats.counts)
	}
	pending, _, _, _ := sources[0].Counts()
	if pending != 1 {
		t.Fatal("cache invalidation removed durable work", pending)
	}
	fresh := q.owners[0].call(ctx, readyCommand{kind: "room"})
	if fresh.err != nil || fresh.cacheEpoch <= old.cacheEpoch {
		t.Fatal("cache generation did not advance", fresh.err)
	}
	stale.cacheEpoch = fresh.cacheEpoch
	if answer := q.owners[0].call(ctx, stale); answer.err != nil || answer.added != 1 {
		t.Fatal("fresh refill could not restore preserved work", answer.err, answer.added)
	}
}
