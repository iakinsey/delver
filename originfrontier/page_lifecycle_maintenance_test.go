package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestNativePeriodicMaintenanceVisitsEveryPhysicalShard(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			settings := LifecyclePolicy{RevisitAfter: time.Hour}
			q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 64, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}, shards)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			at := time.Unix(100, 0)
			for node, backend := range q.backends {
				var w Work
				for n := 0; ; n++ {
					host := fmt.Sprintf("revisit-%d-%d.test", node, n)
					if q.ownerIndex(host) == node {
						w = Work{URL: "http://" + host + "/", Origin: "http://" + host, Site: host}
						break
					}
				}
				if err = backend.(*SpinePageBackend).Store.RecordTerminalForMaintenance(ctx, fmt.Sprint(node), w, at, false, settings); err != nil {
					t.Fatal(err)
				}
			}
			for turn := 0; turn < shards*16; turn++ {
				if _, err = q.processLifecycleMaintenanceAt(ctx, at.Add(2*time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			counts, err := q.Counts()
			if err != nil || counts["pending_and_active"] != int64(shards) {
				t.Fatal("periodic maintenance starved a physical shard", counts, err)
			}
		})
	}
}

func TestNativeLifecycleMaintenanceRotatesOwnersAndPreservesCounters(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			settings := LifecyclePolicy{CompletedFor: time.Millisecond, FailedFor: time.Millisecond, DedupFor: time.Millisecond}
			q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}, shards)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			for node, backend := range q.backends {
				var w Work
				for n := 0; ; n++ {
					host := fmt.Sprintf("owner-%d-%d.test", node, n)
					w = Work{URL: "http://" + host + "/", Origin: "http://" + host, Site: host}
					if q.ownerIndex(host) == node {
						break
					}
				}
				if err = backend.(*SpinePageBackend).Store.RecordTerminalForMaintenance(ctx, "terminal", w, time.Unix(100, 0), false, settings); err != nil {
					t.Fatal(err)
				}
			}
			before, err := q.Counts()
			if err != nil {
				t.Fatal(err)
			}
			for node := 0; node < shards; node++ {
				worked, e := q.ProcessLifecycleMaintenance(ctx)
				if e != nil || !worked {
					t.Fatal(node, worked, e)
				}
			}
			for node := 0; node < shards; node++ {
				worked, e := q.ProcessLifecycleMaintenance(ctx)
				if e != nil || worked {
					t.Fatal("empty maintenance loop", node, worked, e)
				}
			}
			after, err := q.Counts()
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"pending_and_active", "completed", "failed", "purged"} {
				if before[key] != after[key] {
					t.Fatal("retention altered execution counts", before, after)
				}
			}
		})
	}
}

func TestNativeLifecycleCleanupBudgetAndCadenceAreSharedAcrossShards(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := LifecyclePolicy{CompletedFor: time.Second, FailedFor: time.Second, DedupFor: 2 * time.Second, CleanupInterval: time.Hour, CleanupBatchSize: 3}
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	at := time.Unix(100, 0)
	for node, b := range q.backends {
		for n := 0; n < 4; n++ {
			var w Work
			for k := 0; ; k++ {
				host := fmt.Sprintf("cleanup-%d-%d-%d.test", node, n, k)
				if q.ownerIndex(host) == node {
					w = Work{URL: "http://" + host + "/", Origin: "http://" + host, Site: host}
					break
				}
			}
			if err = b.(*SpinePageBackend).Store.RecordTerminalForMaintenance(ctx, fmt.Sprintf("terminal-%d", n), w, at, false, settings); err != nil {
				t.Fatal(err)
			}
		}
	}
	countDue := func(now time.Time) int {
		t.Helper()
		n := 0
		for _, b := range q.backends {
			for _, kind := range []byte{'d', 'u'} {
				rows, e := b.(*SpinePageBackend).Store.TerminalMaintenance(ctx, kind, now, 128)
				if e != nil {
					t.Fatal(e)
				}
				n += len(rows)
			}
		}
		return n
	}
	now := at.Add(10 * time.Second)
	before := countDue(now)
	for n := 0; n < 24; n++ {
		if _, err = q.processLifecycleMaintenanceAt(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	if removed := before - countDue(now); removed != 3 {
		t.Fatal("cleanup budget multiplied by shards or was not exhausted", removed)
	}
	// A new interval admits exactly the next shared budget, without touching
	// unrelated queue/report accounting.
	for n := 0; n < 24; n++ {
		if _, err = q.processLifecycleMaintenanceAt(ctx, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if removed := before - countDue(now.Add(time.Hour)); removed != 6 {
		t.Fatal("cleanup cadence/budget changed", removed)
	}
}

func TestNativePeriodicMaintenanceReachesWorkBehindActiveDuePrefix(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := LifecyclePolicy{RevisitAfter: time.Hour}
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 64, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}
	path := filepath.Join(root, "native")
	q, err := OpenSpineQueue(ctx, path, options, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if q != nil {
			q.Close()
		}
	}()
	store := q.backends[0].(*SpinePageBackend).Store
	at := time.Unix(100, 0)
	now := at.Add(2 * time.Hour)
	for n := 0; n < 17; n++ {
		w := Work{URL: fmt.Sprintf("http://fixture.test/%d", n), Origin: "http://fixture.test", Site: "fixture.test", Depth: 4, Hops: 2, Repeated: true}
		if err = store.RecordTerminalForMaintenance(ctx, fmt.Sprint(n), w, at, false, settings); err != nil {
			t.Fatal(err)
		}
	}
	// Complete policy reconciliation before selecting a deterministic time-order
	// prefix; this models unfinished deliveries, without making any HTTP requests.
	for n := 0; n < 10; n++ {
		_, done, e := store.ReconcileLifecyclePolicy(ctx, 128)
		if e != nil {
			t.Fatal(e)
		}
		if done {
			break
		}
	}
	due, err := store.TerminalMaintenance(ctx, 'r', now, 128)
	if err != nil || len(due) != 17 {
		t.Fatal(len(due), err)
	}
	var active []Work
	for _, row := range due[:16] {
		active = append(active, row.Work)
	}
	if _, err = store.Append(ctx, "unfinished", active); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 40; n++ {
		if _, err = q.processLifecycleMaintenanceAt(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 17 {
		t.Fatal("unfinished prefix starved a due sibling or duplicated active work", counts, err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = OpenSpineQueue(ctx, path, options, 1)
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 20; n++ {
		if _, err = q.processLifecycleMaintenanceAt(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	counts, err = q.Counts()
	if err != nil || counts["pending_and_active"] != 17 {
		t.Fatal("restart duplicated a periodic revisit", counts, err)
	}
}
