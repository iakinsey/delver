package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

func TestSpineOpenWithoutCapturePreservesVisitedSuppressionAfterRestart(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	receiver, err := report.OpenForMaintenance(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 4 << 20, Policy: policy}
	open := func() *PagedQueue {
		q, err := OpenSpineQueue(ctx, filepath.Join(root, "spine"), options, 4)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.BindReportProjection(receiver); err != nil {
			q.Close()
			t.Fatal(err)
		}
		return q
	}
	q := open()
	defer func() { q.Close() }()
	if q.options.CaptureDerived {
		t.Fatal("ordinary frontier unexpectedly depends on immutable input captures")
	}
	request := message.FetcherRequest{URI: "https://destination.test/page", Origin: "https://first-referrer.test/"}
	if _, err := q.Discover(ctx, []message.FetcherRequest{request}, false); err != nil {
		t.Fatal(err)
	}
	if err := q.Start(); err != nil {
		t.Fatal(err)
	}
	delivery := readyGet(t, q)
	var fetched message.FetcherRequest
	if err := json.Unmarshal(delivery.Message, &fetched); err != nil || fetched.URI != request.URI {
		t.Fatal(fetched, err)
	}
	if err := receiver.Response(ctx, request.URI, 200); err != nil {
		t.Fatal(err)
	}
	if err := q.EndTransaction(delivery, true); err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	request.Origin = "https://second-referrer.test/"
	if _, err := q.Discover(ctx, []message.FetcherRequest{request}, false); err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 0 {
		t.Fatal("restart requeued a visited destination from another referrer", counts, err)
	}
	if q.Performance()["native_history_visited_suppressed"] != 1 {
		t.Fatal("durable visited receipt was not used")
	}
	for n := 0; n < 10; n++ {
		request.Origin = fmt.Sprintf("https://other-referrer-%d.test/", n)
		if _, err := q.Discover(ctx, []message.FetcherRequest{request}, false); err != nil {
			t.Fatal(err)
		}
	}
	if lookups := q.Performance()["native_history_receipt_lookups"]; lookups != 1 {
		t.Fatal("repeated historical hits reread durable receipts instead of warming the bounded hint", lookups)
	}
	// Analysis, rather than the bare queue Discover capability, owns source
	// edges. Suppression must not remove independent referrers from that path.
	sources := []string{"https://first-referrer.test/", "https://second-referrer.test/"}
	for n := 0; n < 10; n++ {
		sources = append(sources, fmt.Sprintf("https://other-referrer-%d.test/", n))
	}
	for n, source := range sources {
		request.Origin = source
		analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: source}, HTTPCode: 200, Success: true, Timestamp: int64(n + 2)}}
		if handled, err := q.CommitAnalysis(ctx, fmt.Sprintf("referrer-%d", n), analysis, []message.FetcherRequest{request}, []report.URL{{URI: request.URI, Origin: source}}); err != nil || !handled {
			t.Fatal(handled, err)
		}
	}
	drainNativeProjection(t, ctx, q)
	if graph, err := receiver.Counts(ctx); err != nil || graph.Edges != 12 || graph.Known != 13 || graph.Visited != 13 {
		t.Fatal("visited hints lost independent referrer edges or changed URL accounting", graph, err)
	}
	if _, err := q.Discover(ctx, []message.FetcherRequest{request}, true); err != nil {
		t.Fatal(err)
	}
	counts, err = q.Counts()
	if err != nil || counts["pending_and_active"] != 1 {
		t.Fatal("visited suppression rejected an explicit revisit", counts, err)
	}
}
