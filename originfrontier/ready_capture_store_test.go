package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

func TestStoredCaptureQueueUsesNativeWorkerContract(t *testing.T) {
	_, policy, _ := originTestStore(t)
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) {
			cores := []*Core{NewCore(), NewCore()}
			for n := 1; n <= 8; n++ {
				name := fmt.Sprintf("s%d.test", n)
				_, err := cores[readyBucket(name, 2)].Add(Work{ID: uint64(n), URL: "http://" + name + "/", Origin: "http://" + name, Site: name, Depth: n})
				if err != nil {
					t.Fatal(err)
				}
			}
			root := filepath.Join(t.TempDir(), "physical")
			q, err := OpenStoredCaptureQueue(context.Background(), cores, root, ReadyQueueOptions{Key: t.Name(), Strategy: strategy, MaxPending: 16, ResidentHeads: true, Policy: policy})
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			_ = q.Start()
			for n := 0; n < 8; n++ {
				m := readyGet(t, q)
				if err = q.EndTransaction(m, true); err != nil {
					t.Fatal(err)
				}
			}
			counts, err := q.Counts()
			if err != nil || counts["pending"] != 0 || counts["completed"] != 8 || counts["leased"] != 0 {
				t.Fatal(counts, err)
			}
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err = OpenStoredCaptureQueue(context.Background(), []*Core{NewCore(), NewCore()}, root, ReadyQueueOptions{MaxPending: 16, Policy: policy, Strategy: strategy}); err == nil {
				t.Fatal("screen silently reimported existing store")
			}
		})
	}
}
