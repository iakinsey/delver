package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
)

// This isolates filtering cost; it is not an end-to-end throughput claim.
func BenchmarkNativeDiscoveryHistoryFilter(b *testing.B) {
	for _, visited := range []bool{false, true} {
		b.Run(fmt.Sprintf("visited=%t", visited), func(b *testing.B) {
			ctx := context.Background()
			policy, root := pageQueueFixture(b)
			q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, NativeURLAccounting: true, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy}, 1)
			if err != nil {
				b.Fatal(err)
			}
			defer q.Close()
			ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
			if err != nil {
				b.Fatal(err)
			}
			defer ledger.Close()
			if err := q.BindReportProjection(ledger); err != nil {
				b.Fatal(err)
			}
			var puts []readyCommand
			var uris []string
			for n := 0; n < 128; n++ {
				uri := fmt.Sprintf("https://destination.test/%d", n)
				puts = append(puts, readyCommand{work: Work{URL: uri, Site: "destination.test", Origin: "https://destination.test"}})
				uris = append(uris, uri)
			}
			want := 128
			if visited {
				sources, err := q.NativeReportSources()
				if err != nil {
					b.Fatal(err)
				}
				if _, err := sources[0].Store.CommitEffects(ctx, NativeEffects{Identity: "historical-visited", AccountURLs: true, Visited: uris}); err != nil {
					b.Fatal(err)
				}
				want = 0
			}
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				answer := q.filterPageDiscoveries(ctx, 0, puts)
				if answer.err != nil || len(answer.puts) != want {
					b.Fatal("filter changed eligibility", len(answer.puts), answer.err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(q.Performance()["native_history_receipt_lookups"])/float64(b.N), "receipt-lookups/op")
		})
	}
}
