package originfrontier

import (
	"context"
	"fmt"
	"testing"
)

// A scheduling turn may use the smallest indivisible source receipt without
// changing that receipt's replay identity or stranding a legacy full-size part.
func TestRoutingOneReceiptTurnPreservesFullPartsAndRemainingDebt(t *testing.T) {
	q, stores := parallelRoutingQueue(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	source := routingSiteForOwner(t, q, 3)
	host := routingSiteForOwner(t, q, 0)
	for event := 0; event < 3; event++ {
		part := RoutingPart{Target: sources[0].Source}
		for item := 0; item < 128; item++ {
			part.Work = append(part.Work, Work{URL: fmt.Sprintf("http://%s/%d/%d", host, event, item), Origin: "http://" + host, Site: host})
		}
		_, err = stores[3].CommitEffects(context.Background(), NativeEffects{
			Identity: fmt.Sprintf("bounded-routing-turn-%d", event), AccountURLs: true,
			Routing: &NativeRouting{Source: "http://" + source + "/", Parts: []RoutingPart{part}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for turn := 0; turn < 3; turn++ {
		worked, err := q.routeDiscoveryTarget(context.Background(), sources, 0, 0, 1)
		if err != nil || !worked {
			t.Fatal("indivisible part did not progress", turn, worked, err)
		}
		if remaining := q.routingDebt(); remaining != uint64(2-turn) {
			t.Fatal("source debt lost or falsely retired", turn, remaining)
		}
		pending, _, _, _ := stores[0].Counts()
		if pending != uint64((turn+1)*128) {
			t.Fatal("full source part was truncated or replayed", turn, pending)
		}
	}
	worked, err := q.routeDiscoveryTarget(context.Background(), sources, 0, 0, 1)
	if err != nil || worked {
		t.Fatal("drained turn created work", worked, err)
	}
}

func TestRoutingSharedBudgetPreservesSmallAndLegacyParts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes []int
		first uint64
	}{
		{"small", []int{10, 10, 10, 10}, 30},
		{"legacy", []int{128, 1}, 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, stores := parallelRoutingQueue(t)
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			source := routingSiteForOwner(t, q, 3)
			host := routingSiteForOwner(t, q, 0)
			total := 0
			for event, size := range tc.sizes {
				part := RoutingPart{Target: sources[0].Source}
				for item := 0; item < size; item++ {
					part.Work = append(part.Work, Work{URL: fmt.Sprintf("http://%s/%d/%d", host, event, item), Origin: "http://" + host, Site: host})
				}
				_, err := stores[3].CommitEffects(context.Background(), NativeEffects{Identity: fmt.Sprint(event), Routing: &NativeRouting{Source: "http://" + source + "/", Parts: []RoutingPart{part}}})
				if err != nil {
					t.Fatal(err)
				}
				total += size
			}
			for turn := 0; turn < 2; turn++ {
				worked, err := q.routeDiscoveryTargetBudget(context.Background(), sources, 0, 0, 128, 32)
				if err != nil || !worked {
					t.Fatal("bounded turn stalled", turn, worked, err)
				}
				pending, _, _, _ := stores[0].Counts()
				expected := uint64(total)
				if turn == 0 {
					expected = tc.first
				}
				if pending != expected || q.routingDebt() != uint64(1-turn) {
					t.Fatal("budget changed indivisible work or debt", turn, pending, q.routingDebt())
				}
			}
			wantFallbacks := uint64(0)
			if tc.name == "legacy" {
				wantFallbacks = 1
			}
			if q.routingBudgetFallbacks.Load() != wantFallbacks {
				t.Fatal("unexpected oversized-head fallback", q.routingBudgetFallbacks.Load())
			}
		})
	}
}

func TestRoutingSharedBudgetDoesNotStarveLargeHeadBehindSmallStream(t *testing.T) {
	q, stores := parallelRoutingQueue(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	host := routingSiteForOwner(t, q, 0)
	appendPart := func(source, size, generation int) {
		t.Helper()
		part := RoutingPart{Target: sources[0].Source}
		for item := 0; item < size; item++ {
			part.Work = append(part.Work, Work{URL: fmt.Sprintf("http://%s/%d/%d/%d", host, source, generation, item), Origin: "http://" + host, Site: host})
		}
		uri := "http://" + routingSiteForOwner(t, q, source) + "/"
		_, err := stores[source].CommitEffects(context.Background(), NativeEffects{Identity: fmt.Sprintf("source-%d-%d", source, generation), Routing: &NativeRouting{Source: uri, Parts: []RoutingPart{part}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	appendPart(1, 128, 0)
	appendPart(2, 10, 0)
	if worked, err := q.routeDiscoveryTargetBudget(context.Background(), sources, 0, 2, 128, 32); err != nil || !worked {
		t.Fatal("small source did not progress", worked, err)
	}
	appendPart(2, 10, 1)
	if worked, err := q.routeDiscoveryTargetBudget(context.Background(), sources, 0, 1, 128, 32); err != nil || !worked {
		t.Fatal("rotated large source did not progress", worked, err)
	}
	if stores[1].view.Load().RoutingRecords != 0 || stores[2].view.Load().RoutingRecords != 1 {
		t.Fatal("smaller peer stole the large source's turn")
	}
	if pending, _, _, _ := stores[0].Counts(); pending != 138 {
		t.Fatal("large source work was lost", pending)
	}
}
