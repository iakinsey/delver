package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

func TestSourceRoutingPreservesDiscoveriesAcrossShardsStrategiesAndRestart(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
			t.Run(fmt.Sprintf("%d/%s", shards, strategy), func(t *testing.T) {
				ctx := context.Background()
				policy, root := pageQueueFixture(t)
				options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, NativeSourceRouting: true, Strategy: strategy, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy}
				open := func() *PagedQueue {
					cores := make([]*Core, shards)
					for i := range cores {
						cores[i] = NewCore()
					}
					q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, cores)
					if err != nil {
						t.Fatal(err)
					}
					return q
				}
				q := open()
				defer func() { q.Close() }()
				receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
				if err != nil {
					t.Fatal(err)
				}
				defer receiver.Close()
				if err = q.BindReportProjection(receiver); err != nil {
					t.Fatal(err)
				}
				analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1}}
				var requests []message.FetcherRequest
				var edges []report.URL
				for i := 0; i < 260; i++ {
					uri := fmt.Sprintf("http://target-%d.test/page", i)
					requests = append(requests, message.FetcherRequest{URI: uri, Origin: analysis.URI, Depth: 2, Hops: 1})
					edges = append(edges, report.URL{URI: uri, Origin: analysis.URI})
				}
				sources, err := q.NativeReportSources()
				if err != nil {
					t.Fatal(err)
				}
				before := make([]int64, shards)
				for i, source := range sources {
					before[i] = source.Store.syncCommits.Load()
				}
				for replay := 0; replay < 2; replay++ {
					if handled, err := q.CommitAnalysis(ctx, "delivery", analysis, requests, edges); err != nil || !handled {
						t.Fatal(handled, err)
					}
				}
				sourceNode := q.ownerIndex(site.Key(analysis.URI))
				for _, source := range sources {
					parts, err := source.Store.RoutingParts(ctx, 0, 128)
					if err != nil {
						t.Fatal(err)
					}
					for _, part := range parts {
						if len(part.Work) > 128 || len(part.Edges) > 128 {
							t.Fatal("routing part exceeds durable transaction bound")
						}
					}
				}
				metrics := q.Performance()
				if metrics["native_routing_tracked_pending_work"] != 260 || metrics["native_routing_tracked_pending_edges"] != 260 || metrics["native_routing_untracked_parts"] != 0 {
					t.Fatal("routing work accounting changed on replay", metrics["native_routing_tracked_pending_work"], metrics["native_routing_tracked_pending_edges"], metrics["native_routing_untracked_parts"])
				}
				for i, source := range sources {
					want := int64(0)
					if i == sourceNode {
						want = 3 // bounded chunks, independent of destination count
					}
					if delta := source.Store.syncCommits.Load() - before[i]; delta != want {
						t.Fatal("analysis still synchronously fanned out", i, delta, want)
					}
				}
				counts, err := q.Counts()
				if err != nil || counts["pending_and_active"] != 0 || counts["routing_pending"] == 0 || q.Len() == 0 {
					t.Fatal("durable routing was lost or treated as drained", counts, err)
				}
				if err = q.Close(); err != nil {
					t.Fatal(err)
				}
				q = open()
				if err = q.BindReportProjection(receiver); err != nil {
					t.Fatal(err)
				}
				drainNativeProjection(t, ctx, q)
				counts, err = q.Counts()
				if err != nil || counts["pending_and_active"] != 260 || counts["routing_pending"] != 0 {
					t.Fatal("routing did not recover exact pending work", counts, err)
				}
				metrics = q.Performance()
				if metrics["native_routing_tracked_pending_work"] != 0 || metrics["native_routing_tracked_pending_edges"] != 0 || metrics["native_routing_untracked_parts"] != 0 {
					t.Fatal("drained routing retained work debt")
				}
				if _, err = q.CommitAnalysis(ctx, "delivery", analysis, requests, edges); err != nil {
					t.Fatal(err)
				}
				if q.routingDebt() != 0 {
					t.Fatal("completed routing resurrected its source parts")
				}
				graph, err := receiver.Counts(ctx)
				if err != nil || graph.Known != 261 || graph.Visited != 1 || graph.Edges != 260 {
					t.Fatal("routing lost graph or accounting facts", graph, err)
				}
			})
		}
	}
}

func TestSourceRoutingTargetCommitBeforeRetirementFailureReplaysOnce(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, NativeSourceRouting: true, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy}
	open := func() *PagedQueue {
		q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore(), NewCore()})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	defer func() { q.Close() }()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1}}
	// This regression exercises a cross-shard outbox, independently of the
	// same-shard source fast path and arbitrary hostname assignments.
	target := routingSiteForOwner(t, q, 1-q.ownerIndex(site.Key(analysis.URI)))
	requests := []message.FetcherRequest{{URI: "http://" + target + "/page", Origin: analysis.URI}}
	if _, err = q.CommitAnalysis(ctx, "delivery", analysis, requests, []report.URL{{URI: requests[0].URI, Origin: analysis.URI}}); err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("injected source retirement failure after destination commit")
	sources[q.ownerIndex(site.Key(analysis.URI))].Store.retireBatch = func(*pebble.Batch) error { return failure }
	if _, err = q.routeDiscoveryPass(ctx, sources); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 1 || counts["routing_pending"] != 1 {
		t.Fatal("target or recoverable source missing", counts, err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	drainNativeProjection(t, ctx, q)
	counts, err = q.Counts()
	if err != nil || counts["pending_and_active"] != 1 || counts["routing_pending"] != 0 {
		t.Fatal("destination replay duplicated work", counts, err)
	}
}

func TestSourceRoutingCoalescesBestPathAndNormalProvenance(t *testing.T) {
	a := NativeEffects{Identity: "one", Work: []Work{{URL: "http://site.test/", Depth: 5, Hops: 3, Repeated: false}}, Edges: []report.URL{{URI: "http://site.test/", Origin: "http://one.test/"}}}
	b := NativeEffects{Identity: "two", Work: []Work{{URL: "http://site.test/", Depth: 2, Hops: 1, Repeated: true}}, Edges: []report.URL{{URI: "http://site.test/", Origin: "http://two.test/"}}}
	c := NativeEffects{Identity: "three", Work: []Work{{URL: "http://site.test/", Depth: 9, Hops: 4, Repeated: true}}}
	inputs := []NativeEffects{a, b, c}
	coalesceRoutedInputs(inputs)
	if len(inputs[0].Work) != 1 || inputs[0].Work[0].Depth != 2 || inputs[0].Work[0].Hops != 1 || inputs[0].Work[0].Repeated || len(inputs[1].Work)+len(inputs[2].Work) != 0 {
		t.Fatal("bounded coalescing lost path or normal provenance", inputs)
	}
	if len(inputs[0].Edges)+len(inputs[1].Edges) != 2 || !inputs[2].ReceiptOnly || inputs[2].Identity != "three" {
		t.Fatal("source edges or independent receipt lost", inputs)
	}
}

func TestSourceRoutingConcurrentOwnersDoNotDuplicateOrPrematurelyDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, NativeSourceRouting: true, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy}
	q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore(), NewCore(), NewCore(), NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	producerDone := make(chan struct{})
	results := make(chan error, 5)
	var workers sync.WaitGroup
	workers.Add(5)
	go func() {
		defer workers.Done()
		defer close(producerDone)
		for page := 0; page < 30; page++ {
			uri := fmt.Sprintf("http://source.test/%d", page)
			analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, HTTPCode: 200, Success: true, Timestamp: 1}}
			var requests []message.FetcherRequest
			var edges []report.URL
			for link := 0; link < 20; link++ {
				target := fmt.Sprintf("http://target-%d.test/", link)
				requests = append(requests, message.FetcherRequest{URI: target, Origin: uri})
				edges = append(edges, report.URL{URI: target, Origin: uri})
			}
			if _, err := q.CommitAnalysis(ctx, fmt.Sprint("delivery-", page), analysis, requests, edges); err != nil {
				results <- err
				return
			}
		}
		results <- nil
	}()
	for worker := 0; worker < 4; worker++ {
		go func() {
			defer workers.Done()
			for {
				debt, err := q.ProjectReports(ctx)
				if err != nil {
					results <- err
					return
				}
				select {
				case <-producerDone:
					if debt == 0 {
						results <- nil
						return
					}
				default:
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	workers.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 20 || counts["routing_pending"] != 0 {
		t.Fatal("independent owner routing duplicated or lost work", counts, err)
	}
	graph, err := receiver.Counts(ctx)
	// Report edges are distinct hostname pairs, not page-to-page occurrences.
	if err != nil || graph.Known != 50 || graph.Visited != 30 || graph.Edges != 20 {
		t.Fatal("concurrent routing lost source edges or returned before projection", graph, err)
	}
	records, err := receiver.Records(ctx, report.RecordQuery{Limit: 50})
	if err != nil || len(records) != 30 {
		t.Fatal("concurrent projection lost separate page observations", len(records), err)
	}
}
