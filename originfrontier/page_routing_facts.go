package originfrontier

import (
	"context"
	"time"

	"github.com/iakinsey/delver/report"
)

// This is exact redundant-work suppression, not URL rejection. A part with
// scheduling/analysis changes or facts absent from either authoritative store
// keeps the ordinary synchronous destination commit and replay receipt.
func (q *PagedQueue) routingFactsAlreadyDurable(ctx context.Context, node int, inputs []NativeEffects) bool {
	receiver := q.reportReceiver.Load()
	if !q.nativeURLAccounting.Load() || receiver == nil || len(inputs) == 0 {
		return false
	}
	var edges []report.URL
	for _, input := range inputs {
		if !input.AccountURLs || input.ReceiptOnly || len(input.Work)+len(input.Visited)+len(input.Repeated) > 0 || input.Record != nil || input.Routing != nil {
			return false
		}
		edges = append(edges, input.Edges...)
		if len(edges) > 128 {
			return false
		}
	}
	if len(edges) == 0 {
		return false
	}
	q.routingFactCandidates.Add(1)
	started := time.Now()
	defer func() {
		if c := q.controller.Load(); c != nil {
			c.Measure("frontier_routing_fact_probe", time.Since(started))
		}
	}()
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	backend, ok := q.backends[node].(*SpinePageBackend)
	if !ok {
		return false
	}
	view, err := backend.Store.acquireSpineView(true)
	if err != nil {
		q.routingFactUnavailable.Add(1)
		return false
	}
	defer view.reader.release()
	cold := view.cold
	if cold == nil || cold.disabled.Load() {
		return false
	}
	slot := cold.acquireReadBuffer()
	if slot == nil {
		return false
	}
	defer func() { releaseNativeHistoryScratch(slot) }()
	seen := map[string]bool{}
	for _, edge := range edges {
		if probeCtx.Err() != nil {
			return false
		}
		uri, host, err := report.Normalize(edge.URI)
		if err != nil {
			return false
		}
		if seen[uri] {
			continue
		}
		seen[uri] = true
		q.routingFactURIProbes.Add(1)
		if !cold.retainsURI(nativeURLKey(uri), host, uri, slot.data[:]) {
			return false
		}
	}
	releaseNativeHistoryScratch(slot)
	slot = nil
	present, err := receiver.HasGraphFacts(probeCtx, edges)
	if err != nil {
		q.routingFactUnavailable.Add(1)
		return false
	}
	return present && probeCtx.Err() == nil
}
