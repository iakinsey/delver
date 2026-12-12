package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

func TestNativeSharedCacheBudgetAcrossLayouts(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		for _, budget := range []int{16, 17, 31, 64, 127, 1024} {
			t.Run(fmt.Sprintf("%d/%d", shards, budget), func(t *testing.T) {
				layout, err := NewLayout(t.TempDir(), shards)
				if err != nil {
					t.Fatal(err)
				}
				layout.CacheMiB = budget
				if err = layout.Validate(); err != nil {
					t.Fatal(err)
				}
				sum := 0
				for node := range layout.Shards {
					sum += layout.ShardCacheMiB(node)
				}
				if sum != budget {
					t.Fatal("cache allocation changed total", sum, budget)
				}
			})
		}
	}
	for _, budget := range []int{0, 15, 1025} {
		layout, _ := NewLayout(t.TempDir(), 4)
		layout.CacheMiB = budget
		if err := layout.Validate(); err == nil {
			t.Fatal("unsupported cache budget accepted", budget)
		}
	}
}

func TestNativeCacheChangePreservesWorkAndCannotBePublishedByFailedOpener(t *testing.T) {
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, CacheBudgetMB: 17, Policy: policy}
	q, err := OpenSpineQueue(context.Background(), path, options, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { q.Close() }()
	if n, err := q.Discover(context.Background(), []message.FetcherRequest{{URI: "http://cache-state.test/pending", Depth: 3, Hops: 1}}, true); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	layout, err := ReadLayout(filepath.Join(path, "ownership.json"))
	if err != nil || layout.CacheMiB != 17 {
		t.Fatal(layout, err)
	}
	competing := options
	competing.CacheBudgetMB = 128
	if other, err := OpenSpineQueue(context.Background(), path, competing, 4); err == nil {
		other.Close()
		t.Fatal("competing opener acquired active databases")
	}
	unchanged, err := ReadLayout(filepath.Join(path, "ownership.json"))
	if err != nil || unchanged.Revision != layout.Revision || unchanged.CacheMiB != 17 {
		t.Fatal("failed opener changed allocation", unchanged, err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	options.CacheBudgetMB = 31
	q, err = OpenSpineQueue(context.Background(), path, options, 4)
	if err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 1 {
		t.Fatal("cache change lost pending work", counts, err)
	}
	changed, err := ReadLayout(filepath.Join(path, "ownership.json"))
	if err != nil || changed.CacheMiB != 31 || changed.Revision != layout.Revision+1 {
		t.Fatal(changed, err)
	}
	if got := q.Performance()["native_cache_budget_bytes"]; got != 31<<20 {
		t.Fatal("configured budget missing from diagnostics", got)
	}
	for node, shard := range layout.Shards {
		if changed.Shards[node] != shard {
			t.Fatal("cache change modified ownership")
		}
	}
}

func TestColdSnapshotBudgetRemainsBoundedPowerOfTwoForAllCacheSizes(t *testing.T) {
	for budget := 1; budget <= 1024; budget++ {
		size := coldSnapshotReserve(budget)
		if size < 64<<10 || size > 4<<20 || size&(size-1) != 0 || size > int64(budget)<<20 {
			t.Fatal("invalid cold snapshot allocation", budget, size)
		}
	}
}
