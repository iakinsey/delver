package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/repetition"
)

func TestPriorityShareIsGlobalAcrossPhysicalShards(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
			shares := []int{10}
			if n == 4 && strategy == BreadthFirst {
				shares = []int{1, 10, 50}
			}
			for _, share := range shares {
				t.Run(fmt.Sprintf("%d/%s/%d", n, strategy, share), func(t *testing.T) {
					policy, root := pageQueueFixture(t)
					settings := repetition.Default()
					settings.AdmissionShare = share
					cores := make([]*Core, n)
					for i := range cores {
						cores[i] = NewCore()
					}
					id := uint64(1)
					for class := 0; class < 2; class++ {
						for node := 0; node < n; node++ {
							host := ""
							for suffix := 0; host == ""; suffix++ {
								candidate := fmt.Sprintf("class-%d-owner-%d-%d.test", class, node, suffix)
								if readyBucket(candidate, n) == node {
									host = candidate
								}
							}
							for j := node; j < 100; j += n {
								work := Work{ID: id, URL: fmt.Sprintf("https://%s/%d", host, j), Origin: "https://" + host, Site: host, Repeated: class == 1}
								id++
								if _, err := cores[node].Add(work); err != nil {
									t.Fatal(err)
								}
							}
						}
					}
					q, err := OpenSpineCaptureQueue(context.Background(), filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 512, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &settings}, cores)
					if err != nil {
						t.Fatal(err)
					}
					defer q.Close()
					gate := make(chan struct{})
					defer func() {
						select {
						case <-gate:
						default:
							close(gate)
						}
					}()
					q.SetDispatchGate(func(ctx context.Context) (func(), error) {
						select {
						case <-gate:
							return func() {}, nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					})
					if err := q.Start(); err != nil {
						t.Fatal(err)
					}
					deadline := time.Now().Add(4 * time.Second)
					for {
						normal, repeated := int64(0), int64(0)
						for _, owner := range q.owners {
							room := owner.call(context.Background(), readyCommand{kind: "room"})
							normal += room.counts["normal_pending"]
							repeated += room.counts["repeated_pending"]
						}
						// Indexed read-ahead must populate both bounded class workbenches
						// even while the first page remains pending.
						if normal == 100 && repeated == 100 {
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("both priority classes did not become resident", normal, repeated)
						}
						time.Sleep(time.Millisecond)
					}
					close(gate)
					count := 0
					for i := 0; i < 100; i++ {
						m := readyGet(t, q)
						active := q.ReadyQueue.delivery(m, "identify", false, nil)
						if active.err != nil || active.work == nil {
							t.Fatal(active.err)
						}
						if active.work.Repeated {
							count++
						}
						if err := q.SaveOutputs(m, nil); err != nil {
							t.Fatal(err)
						}
						if err := q.EndTransaction(m, true); err != nil {
							t.Fatal(err)
						}
					}
					if count != share {
						t.Fatal("repeated share multiplied or changed with shard count", n, strategy, count)
					}
				})
			}
		}
	}
}

func TestColdClassHeadsReachNormalWorkBehindRepeatedPrefix(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	store, err := OpenSpineStore(filepath.Join(root, "store"), "owner", allTestBuckets(), 64, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for batch := 0; batch < 8; batch++ {
		var rows []Work
		for j := 0; j < 128; j++ {
			rows = append(rows, Work{URL: fmt.Sprintf("https://site.test/repeated/%d", batch*128+j), Origin: "https://site.test", Site: "site.test", Repeated: true})
		}
		if _, err := store.AppendUniform(ctx, fmt.Sprint(batch), rows); err != nil {
			t.Fatal(err)
		}
	}
	page, err := store.AppendUniform(ctx, "normal", []Work{{URL: "https://site.test/normal", Origin: "https://site.test", Site: "site.test", Depth: 100}})
	if err != nil {
		t.Fatal(err)
	}
	backend := &SpinePageBackend{Store: store}
	heads, err := backend.ReadyClassHeads(ctx, PageOriginHead{}, 1, BreadthFirst, 0)
	if err != nil || len(heads) != 1 || heads[0].Sequence != int64(page.Sequence) {
		t.Fatal("normal work hidden behind repeated disk prefix", heads, err)
	}
}

func TestPriorityClassBorrowsAllUnusedCapacity(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			policy, root := pageQueueFixture(t)
			settings := repetition.Default()
			core := NewCore()
			for i := 0; i < 16; i++ {
				if _, err := core.Add(Work{ID: uint64(i + 1), URL: fmt.Sprintf("https://site.test/%d", i), Origin: "https://site.test", Site: "site.test", Repeated: repeated}); err != nil {
					t.Fatal(err)
				}
			}
			q, err := OpenSpineCaptureQueue(context.Background(), filepath.Join(root, "queue"), ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &settings}, []*Core{core})
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			if err := q.Start(); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 16; i++ {
				m := readyGet(t, q)
				active := q.ReadyQueue.delivery(m, "identify", false, nil)
				if active.err != nil || active.work == nil || active.work.Repeated != repeated {
					t.Fatal("borrowing changed class or failed", active.err)
				}
				if err := q.SaveOutputs(m, nil); err != nil {
					t.Fatal(err)
				}
				if err := q.EndTransaction(m, true); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestClassReadyDirectorySkipsFutureOriginsAndRebuilds(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "store")
	store, err := OpenSpineStore(path, "owner", allTestBuckets(), 64, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { store.Close() }()
	future := time.Now().Add(time.Hour).UnixNano()
	for batch := 0; batch < 8; batch++ {
		var rows []Work
		for j := 0; j < 128; j++ {
			host := fmt.Sprintf("a-cooling-%d.test", batch*128+j)
			rows = append(rows, Work{URL: "https://" + host + "/", Origin: "https://" + host, Site: host, ReadyAt: future})
		}
		if _, err := store.Append(ctx, fmt.Sprint(batch), rows); err != nil {
			t.Fatal(err)
		}
	}
	ready, err := store.AppendUniform(ctx, "ready", []Work{{URL: "https://zz-ready.test/", Origin: "https://zz-ready.test", Site: "zz-ready.test"}})
	if err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 2; pass++ {
		backend := &SpinePageBackend{Store: store}
		heads, err := backend.ReadyClassHeads(ctx, PageOriginHead{}, 1, BreadthFirst, 0)
		if err != nil || len(heads) != 1 || heads[0].Sequence != int64(ready.Sequence) {
			t.Fatal("cooling origin prefix hid ready work", heads, err)
		}
		if pass == 0 {
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = OpenSpineStore(path, "owner", allTestBuckets(), 64, policy)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.Complete(ctx, ready.Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	backend := &SpinePageBackend{Store: store}
	heads, err := backend.ReadyClassHeads(ctx, PageOriginHead{}, 1, BreadthFirst, 0)
	if err != nil || len(heads) != 0 {
		t.Fatal("terminal or future origin remained runnable", heads, err)
	}
}
