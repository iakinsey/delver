package originfrontier

import (
	"context"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

func TestPagedPhysicalShardCountsAndIdentities(t *testing.T) {
	for _, count := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			policy, root := pageQueueFixture(t)
			layout, err := NewLayout(root, count)
			if err != nil {
				t.Fatal(err)
			}
			open := func() *PagedQueue {
				pages := make([]*PageEvents, count)
				cores := make([]*Core, count)
				for i, shard := range layout.Shards {
					pages[i], err = OpenPageEvents(context.Background(), shard.Path, shard.Token, layout.Buckets(i), layout.CacheMiB/count, policy)
					if err != nil {
						t.Fatal(err)
					}
					cores[i] = NewCore()
				}
				q, e := NewPagedQueue(cores, pages, ReadyQueueOptions{Key: root, Layout: &layout, Strategy: HostDiverse, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, ResidentHeads: true})
				if e != nil {
					t.Fatal(e)
				}
				return q
			}
			q := open()
			defer func() { q.Close() }()
			var requests []message.FetcherRequest
			for i := 0; i < 64; i++ {
				requests = append(requests, message.FetcherRequest{URI: fmt.Sprintf("http://host%d.test/%d", i%16, i)})
			}
			if n, err := q.Discover(context.Background(), requests, false); err != nil || n != 64 {
				t.Fatal(n, err)
			}
			if err = q.Start(); err != nil {
				t.Fatal(err)
			}
			identities := map[string]bool{}
			for i := 0; i < 64; i++ {
				if i == 23 {
					if err = q.Close(); err != nil {
						t.Fatal(err)
					}
					q = open()
					if err = q.Start(); err != nil {
						t.Fatal(err)
					}
				}
				m := readyGet(t, q.ReadyQueue)
				if identities[m.ID] {
					t.Fatal("delivery identity collided or completed work returned", m.ID)
				}
				identities[m.ID] = true
				if err = q.EndTransaction(m, true); err != nil {
					t.Fatal(err)
				}
			}
			counts, err := q.Counts()
			if err != nil || counts["pending"] != 0 || counts["leased"] != 0 || counts["completed"] != 64 {
				t.Fatal(counts, err)
			}
		})
	}
}
