package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/config"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

func TestRetiredArchivePurgesWithoutReactivatingReports(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
			if e != nil {
				t.Fatal(e)
			}
			defer policy.Close()
			source, target := filepath.Join(root, "native"), filepath.Join(root, "retired")
			q, e := next.OpenSpineQueue(ctx, source, next.ReadyQueueOptions{Key: source, Strategy: next.BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, CacheBudgetMB: 16, NativeURLAccounting: true, NativeSourceRouting: true, Policy: policy}, shards)
			if e != nil {
				t.Fatal(e)
			}
			ledger, e := report.Open(filepath.Join(root, "report.sqlite"), false)
			if e != nil {
				t.Fatal(e)
			}
			defer ledger.Close()
			if e = q.BindReportProjection(ledger); e != nil {
				t.Fatal(e)
			}
			for n, host := range []string{"remove.test", "keep.test"} {
				analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://" + host + "/", RequestID: "original"}, Success: true, HTTPCode: 200, Timestamp: int64(n + 1)}}
				child := message.FetcherRequest{URI: "https://" + host + "/child", Origin: analysis.URI}
				if handled, e := q.CommitAnalysis(ctx, host, analysis, []message.FetcherRequest{child}, []report.URL{{URI: child.URI, Origin: analysis.URI}}); e != nil || !handled {
					t.Fatal(handled, e)
				}
			}
			for turn := 0; ; turn++ {
				debt, e := q.PrepareLegacyWorkExport(ctx)
				if e != nil {
					t.Fatal(e)
				}
				if debt == 0 {
					break
				}
				if turn > 100 {
					t.Fatal("routing did not drain")
				}
			}
			if e = q.Close(); e != nil {
				t.Fatal(e)
			}
			cfg := config.Config{}
			cfg.HTTPClient.Protection = policy
			raw, _ := json.Marshal(map[string]interface{}{"Path": target, "Source": source, "Operation": "retire", "cache_budget_mb": 16})
			resource, e := openNativeArchive(ctx, raw, application.RuntimeDependencies{Configuration: cfg})
			if e != nil {
				t.Fatal(e)
			}
			archive := resource.(*nativeArchive)
			defer archive.Close()
			if e = archive.Retire(ctx); e != nil {
				t.Fatal(e)
			}
			// Close the report ledger: archive cleanup must neither open it nor
			// depend on the former active accounting mode.
			if e = ledger.Close(); e != nil {
				t.Fatal(e)
			}
			_, e = policy.Trigger("https://remove.test/", "synthetic", "crawl", "run", 0)
			if !errors.Is(e, protection.ErrBlocked) {
				t.Fatal(e)
			}
			matcher := protection.NewMatcher(nil, []protection.Target{{Site: "remove.test"}})
			match := func(uri string) bool { return matcher.Matches(uri) || matcher.MatchesDomain(uri) }
			if e = archive.PurgeMatching(ctx, match); e != nil {
				t.Fatal(e)
			}
			if e = archive.VerifyNoMatches(ctx, match); e != nil {
				t.Fatal(e)
			}
			reader, e := archive.queue.OpenWorkExport(ctx, next.WorkExportCursor{})
			if e != nil {
				t.Fatal(e)
			}
			defer reader.Close()
			var kept int
			for {
				rows, _, done, e := reader.Next(ctx, 128)
				if e != nil {
					t.Fatal(e)
				}
				for _, row := range rows {
					if row.Work.URL != "https://keep.test/child" {
						t.Fatal("archive retained blocked or unrelated work", row.Work.URL)
					}
					kept++
				}
				if done {
					break
				}
			}
			if kept != 1 {
				t.Fatal("archive purge lost unrelated pending work", kept)
			}
		})
	}
}
