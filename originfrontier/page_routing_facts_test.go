package originfrontier

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/protection"
	"testing"

	"github.com/iakinsey/delver/report"
)

func routingDurableFactsFixture(t *testing.T) (*PagedQueue, []*SpineStore, []SpineReportSource, string, string) {
	q, stores := parallelRoutingQueue(t)
	ctx := context.Background()
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	source := "http://" + routingSiteForOwner(t, q, 0) + "/"
	target := "http://" + routingSiteForOwner(t, q, 1) + "/known"
	edges := []report.URL{{URI: target, Origin: source}}
	if _, err := stores[1].CommitEffects(ctx, NativeEffects{Identity: "existing-fact", AccountURLs: true, Edges: edges}); err != nil {
		t.Fatal(err)
	}
	if _, err := ProjectReportSourcesPass(ctx, q.reportReceiver.Load(), sources); err != nil {
		t.Fatal(err)
	}
	// The optional proof uses the bounded immutable receipt index. An absent
	// index retains ordinary delivery rather than adding history lookups.
	shard := q.options.Layout.Shards[1]
	prepareColdFixture(t, stores[1], shard.Path)
	if err := stores[1].Close(); err != nil {
		t.Fatal(err)
	}
	stores[1], err = OpenSpineStore(shard.Path, shard.Token, q.options.Layout.Buckets(1), q.options.Layout.CacheMiB/len(stores), q.options.Policy)
	if err != nil {
		t.Fatal(err)
	}
	q.backends[1].(*SpinePageBackend).Store = stores[1]
	if err := q.BindReportProjection(q.reportReceiver.Load()); err != nil {
		t.Fatal(err)
	}
	sources, err = q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	return q, stores, sources, source, target
}

func TestRoutingAlreadyDurableFactsDoNotCreateAnotherCommit(t *testing.T) {
	q, stores, sources, source, target := routingDurableFactsFixture(t)
	ctx := context.Background()
	edges := []report.URL{{URI: target, Origin: source}}
	beforeReport, err := q.reportReceiver.Load().Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, identity := range []string{"first-source", "replayed-facts"} {
		if _, err := stores[0].CommitEffects(ctx, NativeEffects{Identity: identity, Routing: &NativeRouting{Source: source, Parts: []RoutingPart{{Target: sources[1].Source, Edges: edges}}}}); err != nil {
			t.Fatal(err)
		}
		beforeSync, beforeSequence := stores[1].syncCommits.Load(), stores[1].view.Load().Next
		if debt, err := q.routeDiscoveryPass(ctx, sources); err != nil || debt != 0 {
			t.Fatal(debt, err)
		}
		if stores[1].syncCommits.Load() != beforeSync || stores[1].view.Load().Next != beforeSequence {
			t.Fatal("already durable facts created another destination journal entry")
		}
	}
	afterReport, err := q.reportReceiver.Load().Counts(ctx)
	if err != nil || afterReport != beforeReport {
		t.Fatal("redundant discovery changed graph or counters", beforeReport, afterReport, err)
	}
}

func TestRoutingFactProofRejectsUnprovenChanges(t *testing.T) {
	for _, name := range []string{"novel-url", "missing-edge", "work", "visited", "receipt-only", "no-accounting", "dirty", "disabled-cache", "missing-cache", "closed-report", "canceled"} {
		t.Run(name, func(t *testing.T) {
			q, stores, _, source, target := routingDurableFactsFixture(t)
			ctx := context.Background()
			input := NativeEffects{Identity: "probe", AccountURLs: true, Edges: []report.URL{{URI: target, Origin: source}}}
			switch name {
			case "novel-url":
				input.Edges[0].URI += "/new"
			case "missing-edge":
				input.Edges[0].Origin = "http://other-independent.test/"
			case "work":
				input.Work = []Work{{URL: target}}
			case "visited":
				input.Visited = []string{target}
			case "receipt-only":
				input.ReceiptOnly = true
			case "no-accounting":
				input.AccountURLs = false
			case "dirty":
				if _, err := stores[1].CommitEffects(ctx, NativeEffects{Identity: "changed-visit", AccountURLs: true, Visited: []string{target}}); err != nil {
					t.Fatal(err)
				}
			case "disabled-cache":
				stores[1].cold.disabled.Store(true)
			case "missing-cache":
				// Publish an immutable test view without the optional accelerator.
				old := stores[1].view.Load()
				copy := *old
				copy.cold = nil
				stores[1].view.Store(&copy)
				defer stores[1].view.Store(old)
			case "closed-report":
				if err := q.reportReceiver.Load().Close(); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if q.routingFactsAlreadyDurable(ctx, 1, []NativeEffects{input}) {
				t.Fatal("unproven input omitted durable delivery")
			}
		})
	}
}

func TestRoutingNovelURLWithExistingHostEdgeRemainsDurable(t *testing.T) {
	q, stores, sources, source, target := routingDurableFactsFixture(t)
	ctx := context.Background()
	novel := target + "/different-page"
	before, err := stores[1].readURLCounts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stores[0].CommitEffects(ctx, NativeEffects{Identity: "new-page", Routing: &NativeRouting{Source: source, Parts: []RoutingPart{{Target: sources[1].Source, Edges: []report.URL{{URI: novel, Origin: source}}}}}}); err != nil {
		t.Fatal(err)
	}
	syncs := stores[1].syncCommits.Load()
	if debt, err := q.routeDiscoveryPass(ctx, sources); err != nil || debt != 0 {
		t.Fatal(debt, err)
	}
	after, err := stores[1].readURLCounts(ctx, "")
	if err != nil || after.Known != before.Known+1 || stores[1].syncCommits.Load() <= syncs {
		t.Fatal("new exact URL lost", before, after, err)
	}
}

func TestRoutingDurableFactsReplayAfterInterruptionBeforeRetirement(t *testing.T) {
	q, stores, sources, source, target := routingDurableFactsFixture(t)
	ctx := context.Background()
	if _, err := stores[0].CommitEffects(ctx, NativeEffects{Identity: "interrupted-source", Routing: &NativeRouting{Source: source, Parts: []RoutingPart{{Target: sources[1].Source, Edges: []report.URL{{URI: target, Origin: source}}}}}}); err != nil {
		t.Fatal(err)
	}
	beforeSync, beforeSequence := stores[1].syncCommits.Load(), stores[1].view.Load().Next
	if debt, err := q.routeDiscoveryPassPhased(ctx, sources); err != nil || debt == 0 {
		t.Fatal("source must remain until retirement", debt, err)
	}
	// Lose the non-durable continuation and reopen its authoritative source.
	// The destination deliberately has no new replay receipt: exact committed
	// facts must prove the repeated delivery again.
	q.routingContinuations[1].Store(nil)
	shard := q.options.Layout.Shards[0]
	if err := stores[0].Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	stores[0], err = OpenSpineStore(shard.Path, shard.Token, q.options.Layout.Buckets(0), q.options.Layout.CacheMiB/len(stores), q.options.Policy)
	if err != nil {
		t.Fatal(err)
	}
	q.backends[0].(*SpinePageBackend).Store = stores[0]
	sources, err = q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	if debt, err := q.routeDiscoveryPass(ctx, sources); err != nil || debt != 0 {
		t.Fatal("replayed source did not retire", debt, err)
	}
	if stores[1].syncCommits.Load() != beforeSync || stores[1].view.Load().Next != beforeSequence {
		t.Fatal("replay wrote redundant destination facts")
	}
}

func TestRoutingFactSuppressionCannotResurrectPurgedSite(t *testing.T) {
	q, stores, sources, source, target := routingDurableFactsFixture(t)
	ctx := context.Background()
	if _, err := stores[0].CommitEffects(ctx, NativeEffects{Identity: "late-block-source", Routing: &NativeRouting{Source: source, Parts: []RoutingPart{{Target: sources[1].Source, Edges: []report.URL{{URI: target, Origin: source}}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.options.Policy.Trigger(target, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	// Capture-derived queues deliberately report that immutable source copies
	// need separate sanitization. This assertion covers runtime copies only.
	if err := q.PurgeMatching(ctx, func(raw string) bool { return pageBlockedURL(q.options.Policy, raw) }); err == nil || err.Error() != "page cleanup finished; immutable input captures require separate cleanup" {
		t.Fatal("capture cleanup status changed", err)
	}
	if err := q.reportReceiver.Load().PurgeURL(ctx, target); err != nil {
		t.Fatal(err)
	}
	before, err := stores[1].readURLCounts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if debt, err := q.routeDiscoveryPass(ctx, sources); err != nil || debt != 0 {
		t.Fatal(debt, err)
	}
	after, err := stores[1].readURLCounts(ctx, "")
	if err != nil || before != after {
		t.Fatal("blocked routing recreated URL state", before, after, err)
	}
	if _, err := stores[1].CommitEffects(ctx, NativeEffects{Identity: "purged-rediscovery", AccountURLs: true, Edges: []report.URL{{URI: target, Origin: source}}}); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked write accepted", err)
	}
}
