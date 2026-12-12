package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

func TestLegacyPreparationPreservesCommittedUndeliveredDiscoveries(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: shards, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Policy: policy}
			q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), options, shards)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			if err = q.BindReportProjection(ledger); err != nil {
				t.Fatal(err)
			}
			// Dedicated routing must not make paused preparation depend on a
			// worker job being started to service its wakeup channel.
			if err = q.EnableDedicatedRouting(); err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{}
			for n := 0; n < 17; n++ {
				parent := fmt.Sprintf("http://parent-%d.test/", n)
				child := fmt.Sprintf("http://child-%d.test/", n)
				want[child] = true
				analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: parent}, HTTPCode: 200, Success: true, Timestamp: int64(n + 1)}}
				if handled, e := q.CommitAnalysis(ctx, fmt.Sprintf("before-shutdown-%d", n), analysis, []message.FetcherRequest{{URI: child, Origin: parent}}, []report.URL{{URI: child, Origin: parent}}); e != nil || !handled {
					t.Fatal(handled, e)
				}
			}
			if reader, e := q.OpenWorkExport(ctx, WorkExportCursor{}); e == nil {
				reader.Close()
				t.Fatal("export accepted unresolved discovery outboxes")
			}
			before := q.routingDebt()
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, e := q.PrepareLegacyWorkExport(cancelled); !errors.Is(e, context.Canceled) || q.routingDebt() != before {
				t.Fatal("cancelled preparation changed routing", e)
			}
			for turn := 0; ; turn++ {
				debt, e := q.PrepareLegacyWorkExport(ctx)
				if e != nil {
					t.Fatal(e)
				}
				if debt == 0 {
					break
				}
				if turn > 256 {
					t.Fatal("preparation failed to finish", debt)
				}
			}
			reader, e := q.OpenWorkExport(ctx, WorkExportCursor{})
			if e != nil {
				t.Fatal(e)
			}
			defer reader.Close()
			seen := map[string]bool{}
			for {
				rows, _, done, e := reader.Next(ctx, 128)
				if e != nil {
					t.Fatal(e)
				}
				for _, row := range rows {
					if !want[row.Work.URL] || seen[row.Work.URL] || row.Dispatched {
						t.Fatal("changed discovery ownership", row.Work.URL, row.Dispatched)
					}
					seen[row.Work.URL] = true
				}
				if done {
					break
				}
			}
			if len(seen) != len(want) {
				t.Fatal("lost committed discoveries", len(seen), len(want))
			}
		})
	}
}
