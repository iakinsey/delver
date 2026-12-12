package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestBlockedReferrerCleanupRecoversAfterRetrySyncFailure(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, NativeURLAccounting: true}
	path := filepath.Join(root, "native")
	q, err := OpenSpineQueue(ctx, path, options, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { q.Close() }()
	request := message.FetcherRequest{URI: "http://allowed-recovery.test/", Origin: "http://blocked-referrer.test/", ScopeRoot: "http://blocked-referrer.test/", Depth: 3, Hops: 2}
	if _, err = q.Discover(ctx, []message.FetcherRequest{request}, true); err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	first := readyGet(t, q.ReadyQueue)
	q.PauseDispatch(true)
	if _, err = policy.Trigger(request.Origin, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	native := q.backends[0].(*SpinePageBackend)
	injected := errors.New("controlled retry sync failure after reference cleanup")
	native.Store.commitBatch = func(batch *pebble.Batch) error {
		reader := batch.Reader()
		page, delivery := false, false
		for {
			_, key, _, ok, e := reader.Next()
			if e != nil {
				return e
			}
			if !ok {
				break
			}
			if len(key) > 0 {
				page = page || key[0] == 'p'
				delivery = delivery || key[0] == 'd'
			}
		}
		if delivery && !page {
			return injected
		}
		return batch.Commit(pebble.Sync)
	}
	if err = q.EndTransaction(first, false); !errors.Is(err, injected) {
		t.Fatal("retry failure was hidden", err)
	}
	native.Store.commitBatch = nil
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = OpenSpineQueue(ctx, path, options, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	restored := readyGet(t, q.ReadyQueue)
	q.PauseDispatch(true)
	var actual message.FetcherRequest
	if err = json.Unmarshal(restored.Message, &actual); err != nil {
		t.Fatal(err)
	}
	if actual.URI != request.URI || actual.Origin != "" || actual.ScopeRoot != "" || actual.Depth != 3 || actual.Hops != 2 {
		t.Fatalf("restart changed work or restored blocked references: %+v", actual)
	}
	if restored.ID != first.ID {
		t.Fatal("restart changed durable delivery identity", first.ID, restored.ID)
	}
	if err = q.EndTransaction(restored, true); err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["leased"] != 0 || counts["pending_and_active"] != 0 {
		t.Fatal("recovered delivery did not settle", counts, err)
	}
}
