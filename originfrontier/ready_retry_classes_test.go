package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/repetition"
)

func TestNativeRetryShareAndRepeatedShareAreIndependentAndGlobal(t *testing.T) {
	for _, shards := range []int{1, 4} {
		for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
			t.Run(fmt.Sprintf("%d/%s", shards, strategy), func(t *testing.T) {
				policy, root := pageQueueFixture(t)
				ctx := context.Background()
				cores := make([]*Core, shards)
				for i := range cores {
					cores[i] = NewCore()
				}
				var id uint64
				for class := 0; class < priorityClassCount; class++ {
					for n := 0; n < 200; n++ {
						node := n % shards
						host := ""
						for suffix := 0; host == ""; suffix++ {
							candidate := fmt.Sprintf("class-%d-node-%d-%d.test", class, node, suffix)
							if readyBucket(candidate, shards) == node {
								host = candidate
							}
						}
						id++
						w := Work{ID: id, URL: fmt.Sprintf("http://%s/%d", host, n), Origin: "http://" + host, Site: host, Repeated: class == 1, Retry: class == 2}
						if class == 2 {
							w.Extra = `{"attempt":1}`
						}
						if _, err := cores[node].Add(w); err != nil {
							t.Fatal(err)
						}
					}
				}
				repeated := repetition.Default()
				repeated.AdmissionShare = 10
				retry := nativeRetryFixture()
				retry.Share = .2
				q, err := OpenSpineCaptureQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 1024, HistoryBytes: 1 << 20, Policy: policy, RepeatedPages: &repeated, Retry: &retry}, cores)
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
				if err = q.Start(); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(5 * time.Second)
				for {
					var counts [priorityClassCount]int64
					for _, owner := range q.owners {
						room := owner.call(ctx, readyCommand{kind: "room"})
						for c, name := range []string{"normal_pending", "repeated_pending", "retry_pending"} {
							counts[c] += room.counts[name]
						}
					}
					if counts[0] == 200 && counts[1] == 200 && counts[2] == 200 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("classes failed to become resident", counts)
					}
					time.Sleep(time.Millisecond)
				}
				close(gate)
				var counts [priorityClassCount]int
				for n := 0; n < 100; n++ {
					m := readyGet(t, q)
					active := q.ReadyQueue.delivery(m, "identify", false, nil)
					if active.err != nil || active.work == nil {
						t.Fatal(active.err)
					}
					counts[workClass(*active.work)]++
					if err = q.EndTransaction(m, true); err != nil {
						t.Fatal(err)
					}
				}
				if counts[2] != 20 || counts[1] != 8 || counts[0] != 72 {
					t.Fatal("retry and repeated shares interfered", counts)
				}
			})
		}
	}
}
