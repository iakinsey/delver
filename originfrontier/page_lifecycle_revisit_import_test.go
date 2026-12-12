package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

func TestFutureRevisitMigrationRemainsColdAcrossShardsStrategiesAndRestart(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
			t.Run(fmt.Sprintf("%d/%s", shards, strategy), func(t *testing.T) {
				ctx := context.Background()
				policy, root := pageQueueFixture(t)
				path := filepath.Join(root, "native")
				settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: 2 * time.Hour, DedupFor: 3 * time.Hour, RevisitAfter: time.Hour}
				options := ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 256, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}
				q, err := OpenSpineQueue(ctx, path, options, shards)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if q != nil {
						q.Close()
					}
				}()
				due := time.Now().Add(24 * time.Hour).UnixNano()
				page := frontier.RevisitMigrationPage{Scanned: 128, Done: true}
				for n := 0; n < 128; n++ {
					page.Records = append(page.Records, frontier.RevisitMigrationRecord{Request: message.FetcherRequest{URI: fmt.Sprintf("http://future-%03d.test/page", n), Depth: 4, Hops: 2}, Due: due, Origins: []int64{7, 13}, Repeated: n%2 == 0, NormalPinned: n%3 == 0})
				}
				for replay := 0; replay < 2; replay++ {
					if err = q.ImportRevisitMigrationPage(ctx, "migration-page", page); err != nil {
						t.Fatal(err)
					}
				}
				if counts, e := q.Counts(); e != nil || counts["pending_and_active"] != 0 {
					t.Fatal("future history inflated active demand", counts, e)
				}
				if err = q.Close(); err != nil {
					t.Fatal(err)
				}
				options.Lifecycle = nil // ordinary reopening adopts consistent stored policy
				q, err = OpenSpineQueue(ctx, path, options, shards)
				if err != nil {
					t.Fatal(err)
				}
				total := 0
				for _, backend := range q.backends {
					store := backend.(*SpinePageBackend).Store
					if _, _, pages, origins := store.Counts(); pages != 0 || origins != 0 {
						t.Fatal("cold future records created active scheduling heads", pages, origins)
					}
					rows, e := store.TerminalMaintenance(ctx, 'r', time.Unix(0, due), 128)
					if e != nil {
						t.Fatal(e)
					}
					total += len(rows)
					for _, row := range rows {
						var n int
						if _, e = fmt.Sscanf(row.Work.Site, "future-%03d.test", &n); e != nil {
							t.Fatal(e)
						}
						if row.Work.Repeated != (n%2 == 0 && n%3 != 0) || row.Work.Depth != 4 || row.Work.Hops != 2 || row.CompletedAt != 0 || len(row.ImportedOrigins) != 2 {
							t.Fatal("migration changed priority, traversal, or provenance", row)
						}
					}
				}
				if total != 128 {
					t.Fatal("future obligations lost or duplicated across shards", total)
				}
			})
		}
	}
}
