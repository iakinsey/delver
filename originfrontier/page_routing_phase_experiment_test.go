package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"path/filepath"
	"testing"
)

func TestPhasedRoutingDurableBoundaryAndRestart(t *testing.T) {
	for _, mode := range []string{"restart", "target-failure", "retirement-failure", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			q, stores := parallelRoutingQueue(t)
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			twoTargetRoutingFixture(t, q, sources)
			fault := errors.New("controlled phased failure")
			if mode == "target-failure" {
				stores[0].commitBatch = func(*pebble.Batch) error { return fault }
			}
			if mode == "blocked" {
				host := routingSiteForOwner(t, q, 0)
				if _, err := q.options.Policy.Trigger("http://"+host+"/new", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
			}
			debt, err := q.routeDiscoveryPassPhased(ctx, sources)
			if mode == "target-failure" {
				if !errors.Is(err, fault) || debt != 2 {
					t.Fatal("lost source on partial target commit", debt, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if mode == "restart" || mode == "retirement-failure" {
				if debt != 2 {
					t.Fatal("retired source in destination phase", debt)
				}
				for n := 0; n < 2; n++ {
					pending, _, _, _ := stores[n].Counts()
					if pending != 1 {
						t.Fatal("destination not durable before source retirement", n, pending)
					}
				}
			}
			if mode == "retirement-failure" {
				stores[3].retireBatch = func(*pebble.Batch) error { return fault }
				if debt, err = q.routeDiscoveryPassPhased(ctx, sources); !errors.Is(err, fault) || debt != 2 {
					t.Fatal("retirement failure lost obligations", debt, err)
				}
			}
			if mode == "target-failure" {
				if debt, err = q.routeDiscoveryPassPhased(ctx, sources); !errors.Is(err, fault) || debt != 1 {
					t.Fatal("successful peer was not retired independently", debt, err)
				}
			}
			options, layout, receiver := q.options, q.options.Layout, q.reportReceiver.Load()
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			q, err = OpenSpineCaptureQueue(ctx, filepath.Dir(layout.Shards[0].Path), options, []*Core{NewCore(), NewCore(), NewCore(), NewCore()})
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			if err = q.BindReportProjection(receiver); err != nil {
				t.Fatal(err)
			}
			sources, err = q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			for turn := 0; turn < 12 && q.routingDebt() > 0; turn++ {
				if _, err = q.routeDiscoveryPassPhased(ctx, sources); err != nil {
					t.Fatal(err)
				}
			}
			if q.routingDebt() != 0 {
				t.Fatal("source debt did not drain", q.routingDebt())
			}
			for n := 0; n < 2; n++ {
				want := uint64(1)
				if mode == "blocked" && n == 0 {
					want = 0
				}
				pending, _, _, _ := sources[n].Store.Counts()
				if pending != want {
					t.Fatal("lost, duplicated or resurrected destination", n, pending, want)
				}
			}
			for _, source := range sources {
				if source.Store.failure.Load() != nil {
					t.Fatal("recovered owner remains failed")
				}
			}
		})
	}
}

func TestPhasedRoutingRetiresContinuationBeforeNewSourcePrefix(t *testing.T) {
	ctx := context.Background()
	q, stores := parallelRoutingQueue(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	twoTargetRoutingFixture(t, q, sources)
	if debt, err := q.routeDiscoveryPassPhased(ctx, sources); err != nil || debt != 2 {
		t.Fatal(debt, err)
	}
	// A newer source now fills the entire rotating read budget. It must not
	// postpone acknowledgment of the previous destination's committed receipt.
	host := routingSiteForOwner(t, q, 0)
	part := RoutingPart{Target: sources[0].Source}
	for i := 0; i < 64; i++ {
		part.Work = append(part.Work, Work{URL: fmt.Sprintf("http://%s/new-prefix/%d", host, i), Origin: "http://" + host, Site: host})
	}
	if _, err := stores[0].CommitEffects(ctx, NativeEffects{Identity: "new-prefix", AccountURLs: true, Routing: &NativeRouting{Source: "http://" + host + "/source", Parts: []RoutingPart{part}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.routeDiscoveryPassPhased(ctx, sources); err != nil {
		t.Fatal(err)
	}
	if got := stores[3].view.Load().RoutingRecords; got != 0 {
		t.Fatal("committed retirement hidden behind newer source prefix", got)
	}
	if got := stores[0].view.Load().RoutingRecords; got != 1 {
		t.Fatal("newer source was discarded", got)
	}
	for turn := 0; turn < 8 && q.routingDebt() > 0; turn++ {
		if _, err := q.routeDiscoveryPassPhased(ctx, sources); err != nil {
			t.Fatal(err)
		}
	}
	if q.routingDebt() != 0 {
		t.Fatal("routing debt did not drain")
	}
}
