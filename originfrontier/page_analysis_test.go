package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeAnalysisCommitKeepsAllSourceEdgesAndReplaysOnce(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: HostDiverse, MaxPending: 16, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy}
	q, e := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore(), NewCore()})
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	var requests []message.FetcherRequest
	var edges []report.URL
	for i := 0; i < 260; i++ {
		uri := fmt.Sprintf("http://target-%d.test/page", i)
		requests = append(requests, message.FetcherRequest{URI: uri, Origin: "http://source.test/", Depth: 2, Hops: 1})
		edges = append(edges, report.URL{URI: uri, Origin: "http://source.test/"})
	}
	// Duplicate anchors do not create extra pending requests or graph rows.
	requests = append(requests, requests[0])
	edges = append(edges, edges[0])
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1}}
	for i := 0; i < 2; i++ {
		if handled, e := q.CommitAnalysis(ctx, "delivery", analysis, requests, edges); e != nil || !handled {
			t.Fatal(handled, e)
		}
	}
	counts, e := q.Counts()
	if e != nil || counts["pending_and_active"] != 260 {
		t.Fatal(counts, e)
	}
	drainNativeProjection(t, ctx, q)

	graph, e := receiver.Counts(ctx)
	if e != nil || graph.Known != 261 || graph.Visited != 1 || graph.Edges != 260 {
		t.Fatal(graph, e)
	}
	records, e := receiver.Records(ctx, report.RecordQuery{Limit: 50})
	if e != nil || len(records) != 1 {
		t.Fatal(records, e)
	}
}

func TestNativeAnalysisConcurrentReplayDoesNotFailOnChangedHints(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, e := OpenSpineCaptureQueue(ctx, root+"/spine", ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy}, []*Core{NewCore()})
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1}}
	requests := []message.FetcherRequest{{URI: "http://target.test/", Origin: analysis.URI}}
	edges := []report.URL{{URI: requests[0].URI, Origin: analysis.URI}}
	var wg sync.WaitGroup
	errors := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := q.CommitAnalysis(ctx, "same-delivery", analysis, requests, edges)
			errors <- e
		}()
	}
	wg.Wait()
	close(errors)
	for e := range errors {
		if e != nil {
			t.Fatal(e)
		}
	}
	counts, e := q.Counts()
	if e != nil || counts["pending_and_active"] != 1 {
		t.Fatal(counts, e)
	}
	drainNativeProjection(t, ctx, q)

	graph, e := receiver.Counts(ctx)
	if e != nil || graph.Known != 2 || graph.Visited != 1 || graph.Edges != 1 {
		t.Fatal(graph, e)
	}
}

func TestNativeAnalysisRetainsSynchronousGraphForPurgeDepth(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, e := OpenSpineCaptureQueue(ctx, root+"/spine", ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy, SynchronousGraph: true}, []*Core{NewCore()})
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	if handled, e := q.CommitAnalysis(ctx, "delivery", message.CompositeAnalysis{}, nil, nil); e != nil || handled {
		t.Fatal("bypassed existing graph-before-admission path", handled, e)
	}
}
