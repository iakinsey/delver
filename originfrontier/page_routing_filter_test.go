package originfrontier

import (
	"context"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/report"
)

func TestRoutingGroupFilterPreservesIndependentReceiptsAndEdges(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 1)
	ctx := context.Background()
	c, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	q.controller.Store(c)
	visited := Work{URL: "http://receipt-site-0.test/page/0", Origin: "http://receipt-site-0.test", Site: "receipt-site-0.test"}
	novel := Work{URL: "http://independent.test/new", Origin: "http://independent.test", Site: "independent.test", Depth: 4, Hops: 2, Repeated: true, Source: "http://source.test/"}
	better := novel
	better.Depth = 2
	better.Repeated = false
	edges := []report.URL{{URI: visited.URL, Origin: novel.Source}, {URI: novel.URL, Origin: novel.Source}}
	inputs := []NativeEffects{
		{Identity: "first", AccountURLs: true, Work: []Work{visited, novel}, Edges: edges},
		{Identity: "second", AccountURLs: true, Work: []Work{better}, Edges: edges[1:]},
		{Identity: "edges-only", AccountURLs: true, Work: []Work{visited}, Edges: edges[:1]},
	}
	got, err := q.filterRoutedInputs(ctx, 0, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Identity != "first" || got[1].Identity != "second" || got[2].Identity != "edges-only" {
		t.Fatal("source receipts changed", got)
	}
	if !reflect.DeepEqual(got[0].Work, []Work{novel}) || !reflect.DeepEqual(got[1].Work, []Work{better}) || got[2].Work != nil {
		t.Fatal("history filter changed path/provenance or source positions", got)
	}
	if !reflect.DeepEqual(got[0].Edges, edges) || !reflect.DeepEqual(got[1].Edges, edges[1:]) || !reflect.DeepEqual(got[2].Edges, edges[:1]) {
		t.Fatal("filter changed graph facts", got)
	}
	for _, input := range got {
		if !input.AccountURLs {
			t.Fatal("accounting disabled")
		}
	}
	if count := c.Snapshot().Latencies["frontier_discovery_filter"].Count; count != 1 {
		t.Fatal("routing group made repeated owner/history passes", count)
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 0 {
		t.Fatal("filter published work before commit", counts, err)
	}
}

func TestRoutingGroupFilterBoundsAndCancellation(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 1)
	ctx := context.Background()
	for _, inputs := range [][]NativeEffects{make([]NativeEffects, 129), {{Work: make([]Work, 129)}}} {
		if _, err := q.filterRoutedInputs(ctx, 0, inputs); err == nil {
			t.Fatal("unbounded group accepted")
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := q.filterRoutedInputs(canceled, 0, []NativeEffects{{Identity: "empty"}}); err == nil {
		t.Fatal("canceled group accepted")
	}
}
