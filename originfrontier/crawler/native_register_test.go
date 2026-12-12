package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/config"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeResourceOwnsClosedCleanupLedgerButBorrowsLiveLedger(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	c := config.LoadConfig()
	c.API.OperationsPath = filepath.Join(root, "state.json")
	c.HTTPClient.Protection = policy
	c.HTTPClient.RequireProxy = false
	c.HTTPClient.Socks5Url = ""
	c.HTTPClient.AllowedHostSuffixes = nil
	c.HTTPClient.RestrictedPurgeDepth = 2
	repeated, traps := repetition.Default(), trap.Default()
	c.RepeatedPages, c.Traps = &repeated, &traps
	ledger, err := report.OpenForMaintenance(c.API.OperationsPath+".report.sqlite", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	raw, err := json.Marshal(map[string]interface{}{"path": filepath.Join(root, "native"), "strategy": "breadth_first", "shards": 4, "max_pending": 32, "history_bytes": 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	resource, err := openNativeResource(ctx, raw, application.RuntimeDependencies{Reporter: ledger, Configuration: c})
	if err != nil {
		t.Fatal("ordinary direct-web configuration failed", err)
	}
	q := resource.(*next.PagedQueue)
	defer q.Close()
	for _, uri := range []string{"https://blocked.test/page", "https://unrelated.test/page"} {
		if _, err := q.Discover(ctx, []message.FetcherRequest{{URI: uri}}, false); err != nil {
			t.Fatal(err)
		}
		if err := ledger.Response(ctx, uri, 200); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Counts(ctx); err != nil {
		t.Fatal("resource closed a borrowed runtime ledger", err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	resource, err = openNativeResource(ctx, raw, application.RuntimeDependencies{Configuration: c})
	if err != nil {
		t.Fatal("closed cleanup could not open its existing ledger", err)
	}
	owned := resource.(*nativeQueueWithReport)
	defer owned.Close()
	if err := owned.Start(); err == nil {
		t.Fatal("closed cleanup resource started without its graph startup barrier")
	}
	participant := resource.(application.ProtectionParticipant)
	participant.SetProtection(policy)
	match := func(uri string) bool { return strings.Contains(uri, "blocked.test") }
	if err := participant.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err := participant.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
	counts, err := owned.Counts()
	if err != nil || counts["pending_and_active"] != 1 {
		t.Fatal("cleanup changed unrelated pending work", counts, err)
	}
	if err := owned.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := owned.reporter.Counts(ctx); err == nil {
		t.Fatal("owned cleanup ledger was not closed")
	}
}

func TestNativeResourceUsesDurableSourceOwnedRouting(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	c := config.LoadConfig()
	c.HTTPClient.Protection = policy
	c.HTTPClient.RestrictedPurgeDepth = 0
	c.HTTPClient.AllowedHostSuffixes = nil
	c.Traps, c.RepeatedPages = nil, nil
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	raw, _ := json.Marshal(map[string]interface{}{"path": filepath.Join(root, "native"), "strategy": "breadth_first", "shards": 4, "max_pending": 32, "history_bytes": 1 << 20})
	open := func() *next.PagedQueue {
		t.Helper()
		r, err := openNativeResource(ctx, raw, application.RuntimeDependencies{Reporter: ledger, Configuration: c})
		if err != nil {
			t.Fatal(err)
		}
		return r.(*next.PagedQueue)
	}
	q := open()
	defer func() { q.Close() }()
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1}}
	var requests []message.FetcherRequest
	var edges []report.URL
	for i := 0; i < 260; i++ {
		uri := fmt.Sprintf("https://target-%d.test/page", i)
		requests = append(requests, message.FetcherRequest{URI: uri, Origin: analysis.URI})
		edges = append(edges, report.URL{URI: uri, Origin: analysis.URI})
	}
	for replay := 0; replay < 2; replay++ {
		if handled, err := q.CommitAnalysis(ctx, "source-routing-delivery", analysis, requests, edges); err != nil || !handled {
			t.Fatal(handled, err)
		}
	}
	if got := q.Performance()["native_routing_tracked_pending_work"]; got != 260 {
		t.Fatalf("native constructor bypassed durable source routing: pending work %v", got)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	for turn := 0; turn < 100; turn++ {
		debt, err := q.ProjectReports(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if debt == 0 {
			break
		}
		if turn == 99 {
			t.Fatal("routing did not drain after restart")
		}
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 260 || counts["routing_pending"] != 0 {
		t.Fatal(counts, err)
	}
	graph, err := ledger.Counts(ctx)
	if err != nil || graph.Known != 261 || graph.Visited != 1 || graph.Edges != 260 {
		t.Fatal(graph, err)
	}
}

func TestNativeResourceUsesExistingHTTPRetryConfiguration(t *testing.T) {
	for _, limit := range []int{0, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer policy.Close()
			ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			c := config.LoadConfig()
			c.HTTPClient.Protection = policy
			c.HTTPClient.MaxRetries = limit
			c.HTTPClient.RetryDelay = 200 * time.Millisecond
			c.HTTPClient.RetryMaxDelay = time.Second
			fetch := flow.Default()
			fetch.RetryShare = .25
			c.Fetch = &fetch
			path := filepath.Join(root, "native")
			raw, _ := json.Marshal(map[string]interface{}{"path": path, "strategy": "breadth_first", "shards": 4, "max_pending": 32, "history_bytes": 1 << 20})
			resource, err := openNativeResource(ctx, raw, application.RuntimeDependencies{Reporter: ledger, Configuration: c})
			if err != nil {
				t.Fatal(err)
			}
			q := resource.(*next.PagedQueue)
			defer func() { q.Close() }()
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			layout, err := next.ReadLayout(filepath.Join(path, "ownership.json"))
			if err != nil {
				t.Fatal(err)
			}
			store := sources[layout.Owner("retry.test")].Store
			work := next.Work{URL: "http://retry.test/page", Origin: "http://retry.test", Site: "retry.test", Depth: 4, Hops: 2}
			pages, err := store.Append(ctx, "input", []next.Work{work})
			if err != nil {
				t.Fatal(err)
			}
			out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work.URL, RequestID: "request"}, HTTPCode: 503, Retryable: true, FailureClass: "http_5xx", Timestamp: time.Now().Unix()}, types.FetcherResponseType)
			if err != nil {
				t.Fatal(err)
			}
			before := time.Now().UnixNano()
			for replay := 0; replay < 2; replay++ {
				if err = (&next.SpinePageBackend{Store: store}).SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{out}); err != nil {
					t.Fatal(err)
				}
			}
			want := uint64(1)
			if limit > 0 {
				want = 2
			}
			if pending, _, _, _ := store.Counts(); pending != want {
				t.Fatal("constructor ignored HTTP retry limit or replay duplicated retry", pending, want)
			}
			if limit > 0 {
				frame, e := store.Frame(ctx, pages[0].Sequence+1)
				if e != nil || len(frame.Work) != 1 {
					t.Fatal(frame, e)
				}
				retry := frame.Work[0]
				if !retry.Retry || retry.ReadyAt < before+int64(c.HTTPClient.RetryDelay) || retry.Depth != 4 || retry.Hops != 2 {
					t.Fatal("constructor ignored configured retry delay or traversal", retry)
				}
			}
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			resource, err = openNativeResource(ctx, raw, application.RuntimeDependencies{Reporter: ledger, Configuration: c})
			if err != nil {
				t.Fatal(err)
			}
			q = resource.(*next.PagedQueue)
			counts, err := q.Counts()
			if err != nil || counts["pending_and_active"] != int64(want) {
				t.Fatal("restart changed retry state", counts, err)
			}
		})
	}
}

func TestNativeResourceRetainsConfiguredLifecycleAndImportsFutureWork(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	c := config.LoadConfig()
	c.HTTPClient.Protection = policy
	retention := frontier.Retention{CompletedFor: frontier.Lifetime(time.Hour), FailedFor: frontier.Lifetime(2 * time.Hour), DedupFor: frontier.Lifetime(3 * time.Hour), CleanupInterval: frontier.Lifetime(5 * time.Second), CleanupBatchSize: 7}
	path := filepath.Join(root, "native")
	raw, _ := json.Marshal(map[string]interface{}{"path": path, "strategy": "breadth_first", "shards": 4, "max_pending": 32, "history_bytes": 1 << 20, "retention": retention, "revisit_after": frontier.Lifetime(4 * time.Hour)})
	resource, err := openNativeResource(ctx, raw, application.RuntimeDependencies{Reporter: ledger, Configuration: c})
	if err != nil {
		t.Fatal(err)
	}
	q := resource.(*next.PagedQueue)
	defer func() { q.Close() }()
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/page", RequestID: "request", Depth: 4, Hops: 2}, HTTPCode: 200, Success: true, Timestamp: time.Now().Unix()}}
	if handled, e := q.CommitAnalysis(ctx, "analysis", analysis, nil, nil); e != nil || !handled {
		t.Fatal(handled, e)
	}
	layout, err := next.ReadLayout(filepath.Join(path, "ownership.json"))
	if err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	store := sources[layout.Owner("source.test")].Store
	rows, err := store.TerminalMaintenance(ctx, 'r', time.Now().Add(10*time.Hour), 128)
	if err != nil || len(rows) != 1 {
		t.Fatal("constructor ignored periodic setting", len(rows), err)
	}
	row := rows[0]
	if row.RevisitAt-row.RetentionFrom != int64(4*time.Hour) || row.DetailsUntil-row.RetentionFrom != int64(time.Hour) || row.DedupUntil-row.RetentionFrom != int64(3*time.Hour) {
		t.Fatal("constructor ignored finite retention", row)
	}
	due := time.Now().Add(24 * time.Hour).UnixNano()
	page := frontier.RevisitMigrationPage{Scanned: 1, Done: true, Records: []frontier.RevisitMigrationRecord{{Request: message.FetcherRequest{URI: "http://future.test/page", Depth: 5, Hops: 3}, Due: due, Origins: []int64{7, 13}, NormalPinned: true}}}
	for n := 0; n < 2; n++ {
		if err = q.ImportRevisitMigrationPage(ctx, "legacy-revisits", page); err != nil {
			t.Fatal(err)
		}
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	resource, err = openNativeResource(ctx, raw, application.RuntimeDependencies{Reporter: ledger, Configuration: c})
	if err != nil {
		t.Fatal(err)
	}
	q = resource.(*next.PagedQueue)
	sources, err = q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	rows, err = sources[layout.Owner("future.test")].Store.TerminalMaintenance(ctx, 'r', time.Unix(0, due), 128)
	if err != nil || len(rows) != 1 || rows[0].RevisitAt != due || rows[0].CompletedAt != 0 || rows[0].Work.Depth != 5 || rows[0].Work.Hops != 3 {
		t.Fatal("factory restart lost future migration", rows, err)
	}
}
