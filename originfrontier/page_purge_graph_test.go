package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeSourceRoutingRecordsRawIncomingGraphBeforeChildAdmission(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			repeated, traps := repetition.Default(), trap.Default()
			options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, SynchronousGraph: true, Policy: policy, RepeatedPages: &repeated, Traps: &traps}
			q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), options, shards)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { q.Close() }()
			ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			if err = q.BindReportProjection(ledger); err != nil {
				t.Fatal(err)
			}
			for i, pair := range [][2]string{{"upstream.test", "parent.test"}, {"parent.test", "target.test"}, {"target.test", "outgoing.test"}} {
				source, target := "http://"+pair[0]+"/", "http://"+pair[1]+"/"
				analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: source}, HTTPCode: 200, Success: true, Timestamp: int64(i + 1)}}
				observation := nativeTrapObservation(pair[0], 0, 0)
				observation.URI = source
				analysis.Features = map[string]interface{}{features.UrlField: []string{target}, features.TextField: "public documentation directory contact information resource welcome", features.AdversarialField: features.Adversarial{Structure: &observation}}
				evidence, err := repetition.PrepareEvidence(analysis, []string{target}, repeated)
				if err != nil {
					t.Fatal(err)
				}
				analysis.AnalysisEvidence = &message.AnalysisEvidence{Version: 1, Repeated: evidence}
				delete(analysis.Features, features.TextField)
				if handled, err := q.CommitAnalysis(ctx, fmt.Sprintf("source-%d", i), analysis, []message.FetcherRequest{{URI: target, Origin: source}}, []report.URL{{URI: target, Origin: source}}); err != nil || !handled {
					t.Fatal(handled, err)
				}
			}
			counts, err := q.Counts()
			if err != nil || counts["pending_and_active"] != 0 || counts["routing_pending"] == 0 {
				t.Fatal("fixture routed before synchronous graph check", counts, err)
			}
			targets, _, _, err := ledger.IncomingSites(ctx, "http://target.test/", 2)
			if err != nil || len(targets) != 3 {
				t.Fatal("raw incoming evidence deferred behind routing", targets, err)
			}
			expected := map[string]int{"target.test": 0, "parent.test": 1, "upstream.test": 2}
			for _, target := range targets {
				distance, ok := expected[target.Site]
				if !ok || target.Distance != distance {
					t.Fatal("wrong purge propagation", target)
				}
			}
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			q, err = OpenSpineQueue(ctx, filepath.Join(root, "native"), options, shards)
			if err != nil {
				t.Fatal(err)
			}
			if err = q.BindReportProjection(ledger); err != nil {
				t.Fatal(err)
			}
			counts, err = q.Counts()
			if err != nil || counts["routing_pending"] != 0 {
				t.Fatal("startup did not reconcile deferred graph/accounting", counts, err)
			}
			graph, err := ledger.Counts(ctx)
			if err != nil || graph.Edges != 3 {
				t.Fatal("projection duplicated or lost synchronous edges", graph, err)
			}
		})
	}
}

func TestNativeRedirectReportingRecordsIncomingEdgeBeforeProjection(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, SynchronousGraph: true, Policy: policy}, 1)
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
	if err = ledger.Discover(ctx, []report.URL{{URI: "http://redirect-target.test/", Origin: "http://redirect-source.test/"}}); err != nil {
		t.Fatal(err)
	}
	targets, _, _, err := ledger.IncomingSites(ctx, "http://redirect-target.test/", 1)
	if err != nil || len(targets) != 2 {
		t.Fatal("redirect graph deferred until analysis/projection", targets, err)
	}
	counts, err := ledger.Counts(ctx)
	if err != nil || counts.Edges != 1 || counts.Known != 0 {
		t.Fatal("synchronous redirect changed native accounting", counts, err)
	}
	drainNativeProjection(t, ctx, q)
	counts, err = ledger.Counts(ctx)
	if err != nil || counts.Edges != 1 || counts.Known != 1 {
		t.Fatal("redirect replay lost or duplicated graph/accounting", counts, err)
	}
}

func TestPurgeGraphStartupPreservesColdWorkBeyondResidentWindow(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 1, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Policy: policy}
	path := filepath.Join(root, "native")
	q, e := OpenSpineQueue(ctx, path, options, 1)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { q.Close() }()
	ledger, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer ledger.Close()
	if e = q.BindReportProjection(ledger); e != nil {
		t.Fatal(e)
	}
	if n, e := q.Discover(ctx, []message.FetcherRequest{{URI: "http://occupied.test/"}}, true); e != nil || n != 1 {
		t.Fatal("fixture did not fill frontier", n, e)
	}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://parent.test/"}, Success: true, HTTPCode: 200, Timestamp: 1}}
	if handled, e := q.CommitAnalysis(ctx, "queued-child", analysis, []message.FetcherRequest{{URI: "http://child.test/", Origin: analysis.URI}}, []report.URL{{URI: "http://child.test/", Origin: analysis.URI}}); e != nil || !handled {
		t.Fatal(handled, e)
	}
	if e = q.Close(); e != nil {
		t.Fatal(e)
	}
	options.SynchronousGraph = true
	q, e = OpenSpineQueue(ctx, path, options, 1)
	if e != nil {
		t.Fatal(e)
	}
	// MaxPending is the resident workbench budget in the page-backed model,
	// not a cap on durable cold URLs (also covered by the ordinary40/8 page
	// lifecycle fixture). Cold admission must not wait for HTTP execution.
	startup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if e = q.BindReportProjectionContext(startup, ledger); e != nil {
		t.Fatal("raw graph barrier waited for request capacity", e)
	}
	targets, _, _, e := ledger.IncomingSites(ctx, "http://child.test/", 1)
	if e != nil || len(targets) != 2 {
		t.Fatal("raw incoming graph missing before startup", targets, e)
	}
	counts, e := q.Counts()
	if e != nil || counts["pending_and_active"] != 2 || counts["resident_pending"] > 1 || counts["routing_pending"] != 0 {
		t.Fatal("startup changed durable work or exceeded its resident window", counts, e)
	}
}
