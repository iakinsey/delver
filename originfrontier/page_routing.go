package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/iakinsey/delver/protection"
)

func (q *PagedQueue) routingDebt() uint64 {
	var pending uint64
	for _, backend := range q.backends {
		if native, ok := backend.(*SpinePageBackend); ok {
			pending += native.Store.view.Load().RoutingRecords
		}
	}
	return pending
}

// One ordinary maintenance turn transfers bounded parts to independent
// destinations. It introduces no timer, worker interface or storage backend.
func (q *PagedQueue) routeDiscoveryPass(ctx context.Context, sources []SpineReportSource) (uint64, error) {
	return q.routeDiscoveryPassMode(ctx, sources, false)
}
func (q *PagedQueue) routeDiscoveryPassPhased(ctx context.Context, sources []SpineReportSource) (uint64, error) {
	return q.routeDiscoveryPassMode(ctx, sources, true)
}
func (q *PagedQueue) routeDiscoveryPassMode(ctx context.Context, sources []SpineReportSource, phased bool, shardTurn ...bool) (uint64, error) {
	if len(sources) < 1 || len(sources) > len(q.routingOwners) {
		return q.routingDebt(), errors.New("bounded routing ownership required")
	}
	began := time.Now()
	worked := false
	measure := func(name string, at time.Time) {
		if c := q.controller.Load(); c != nil {
			c.Measure(name, time.Since(at))
		}
	}
	defer func() {
		if worked {
			measure("frontier_routing_pass", began)
		}
	}()
	turn := q.routingTurn.Add(1) - 1
	start := int(turn/uint64(len(sources))) % len(sources)
	before := make([]uint64, len(sources))
	for i, source := range sources {
		before[i] = source.Store.view.Load().Next
	}
	var selected []int
	busy := false
	for step := 0; step < len(sources); step++ {
		node := (int(turn) + step) % len(sources)
		if !q.routingOwners[node].CompareAndSwap(false, true) {
			busy = true
			continue
		}
		found := phased && q.routingContinuations[node].Load() != nil
		for j := 0; !found && j < len(sources); j++ {
			var err error
			found, err = sources[(start+j)%len(sources)].Store.hasRoutingTarget(ctx, sources[node].Source)
			if err != nil {
				q.routingOwners[node].Store(false)
				for _, held := range selected {
					q.routingOwners[held].Store(false)
				}
				return q.routingDebt(), err
			}
			if found {
				break
			}
		}
		if found {
			selected = append(selected, node)
			if len(shardTurn) > 0 && shardTurn[0] {
				break
			}
		} else {
			q.routingOwners[node].Store(false)
		}
	}
	if len(selected) == 0 {
		debt := q.routingDebt()
		if debt > 0 && !busy {
			for i, source := range sources {
				if before[i] != source.Store.view.Load().Next {
					return debt, nil
				}
			}
			return debt, errors.New("routing debt has no destination index")
		}
		return debt, nil
	}

	measure("frontier_routing_directory", began)
	if len(shardTurn) > 0 && shardTurn[0] {
		node := selected[0]
		work, err := func() (work bool, err error) {
			defer func() {
				q.routingOwners[node].Store(false)
				if work && err == nil {
					q.signalRouting()
				}
			}()
			return q.routeDiscoveryTargetBudgetAt(ctx, sources, node, start, 128, 128, began, true)
		}()
		worked = work
		return q.routingDebt(), err
	}
	type targetResult struct {
		worked bool
		err    error
	}
	results := make(chan targetResult, len(selected))
	// At most 128 source receipts across this pass; each independent destination
	// still materializes at most 128 URLs in its existing synchronous transaction.
	offerLimit := 128 / len(selected)
	workBudget := 128
	for _, node := range selected {
		go func(node int) {
			result := func() targetResult {
				defer q.routingOwners[node].Store(false)
				work, err := q.routeDiscoveryTargetBudgetAt(ctx, sources, node, start, offerLimit, workBudget, began, phased)
				return targetResult{work, err}
			}()
			results <- result
		}(node)
	}
	var combined error
	for range selected {
		result := <-results
		worked = worked || result.worked
		combined = errors.Join(combined, result.err)
	}
	return q.routingDebt(), combined
}

// Targets own independent shard transactions. A source acknowledgment is
// removed only after destination commit and pending-work publication. Each
// destination retires independently; the coordinator joins every task.
func (q *PagedQueue) routeDiscoveryTarget(ctx context.Context, sources []SpineReportSource, node, start, offerLimit int) (bool, error) {
	return q.routeDiscoveryTargetBudget(ctx, sources, node, start, offerLimit, 128)
}

func (q *PagedQueue) routeDiscoveryTargetBudget(ctx context.Context, sources []SpineReportSource, node, start, offerLimit, budget int, phases ...bool) (bool, error) {
	return q.routeDiscoveryTargetBudgetAt(ctx, sources, node, start, offerLimit, budget, time.Now(), phases...)
}

func (q *PagedQueue) routeDiscoveryTargetBudgetAt(ctx context.Context, sources []SpineReportSource, node, start, offerLimit, budget int, began time.Time, phases ...bool) (bool, error) {
	phase := ""
	defer func() {
		if phase != "" {
			if c := q.controller.Load(); c != nil {
				// Include directory selection and every probe/owner/storage wait.
				c.Measure(phase, time.Since(began))
			}
		}
	}()
	phased := len(phases) > 0 && phases[0]
	if budget < 1 || budget > 128 {
		return false, errors.New("bounded routing work budget required")
	}
	if phased {
		if plan := q.routingContinuations[node].Load(); plan != nil {
			at := time.Now()
			for source, ids := range plan.sequences {
				if len(ids) > 0 {
					if err := sources[source].Store.RetireRouting(ctx, ids); err != nil {
						return true, err
					}
				}
			}
			if c := q.controller.Load(); c != nil {
				c.Measure("frontier_routing_retire", time.Since(at))
				for _, created := range plan.created {
					q.measureRoutingCompletion(created)
				}
			}
			q.routingContinuations[node].CompareAndSwap(plan, nil)
			q.routingCompleted.Add(uint64(len(plan.created)))
			q.signal()
			return true, nil
		}
	}
	target := sources[node].Source
	worked := false
	at := time.Now()
	measure := func(name string, at time.Time) {
		if c := q.controller.Load(); c != nil {
			c.Measure(name, time.Since(at))
		}
	}
	type offeredPart struct {
		source    int
		part      RoutingPart
		identity  string
		committed bool
	}
	collect := func(budget int) ([]offeredPart, error) {
		var offers []offeredPart
		work, edges, size := 0, 0, 0
		for step := range sources {
			if len(offers) >= offerLimit || work == budget && edges == budget {
				break
			}
			source := (start + step) % len(sources)
			var parts []RoutingPart
			var err error
			if step == 0 && budget < 128 {
				// The first source rotates independently of destination ownership.
				// Inspect its complete head so a continuous stream of smaller
				// parts from peers cannot starve an indivisible legacy part.
				parts, err = sources[source].Store.routingPartsForTargetBudget(ctx, target, 0, 1, 128, 128)
				if err == nil && len(parts) > 0 {
					head := parts[0]
					if len(head.Work) > budget || len(head.Edges) > budget {
						q.routingBudgetFallbacks.Add(1)
						return []offeredPart{{source: source, part: head}}, nil
					}
					if offerLimit > 1 {
						var rest []RoutingPart
						rest, err = sources[source].Store.routingPartsForTargetBudget(ctx, target, head.Sequence, min(31, offerLimit-1), budget-len(head.Work), budget-len(head.Edges))
						parts = append(parts, rest...)
					}
				}
			} else {
				parts, err = sources[source].Store.routingPartsForTargetBudget(ctx, target, 0, min(32, offerLimit-len(offers)), budget-work, budget-edges)
			}
			if err != nil {
				return nil, err
			}
			for _, part := range parts {
				raw, err := json.Marshal(part)
				if err != nil {
					return nil, err
				}
				if len(offers) >= offerLimit || work+len(part.Work) > budget || edges+len(part.Edges) > budget || len(offers) > 0 && size+len(raw) > maximumPageEventBytes-(64<<10) {
					break
				}
				work += len(part.Work)
				edges += len(part.Edges)
				size += len(raw)
				offers = append(offers, offeredPart{source: source, part: part})
			}
		}
		return offers, nil
	}
	offers, err := collect(budget)
	if err != nil {
		return worked, err
	}
	if len(offers) == 0 && budget < 128 {
		// A persisted part is indivisible. Retain the existing full-size path
		// when a legacy head cannot fit its share; never strand that source.
		// The surrounding pass and preparation timers include both reads.
		q.routingBudgetFallbacks.Add(1)
		offers, err = collect(128)
		if err != nil {
			return worked, err
		}
	}
	if len(offers) == 0 {
		// A concurrent purge can remove a selected destination after its
		// directory probe. Leave other targets for the next fair turn.
		return worked, nil
	}
	measure("frontier_routing_read", at)
	worked = true
	retire := make([][]uint64, len(sources))
	var inputs []NativeEffects
	var pending []readyCommand
	retireCount := 0
	replayStarted := time.Now()
	for i := range offers {
		offer := &offers[i]
		id := sha256.Sum256([]byte(fmt.Sprintf("%s/%d/%s", sources[offer.source].Source, offer.part.Sequence, target)))
		offer.identity = fmt.Sprintf("routed-%x", id)
		var err error
		offer.committed, err = sources[node].Store.hasEffect(ctx, offer.identity)
		if err != nil {
			return worked, err
		}
		if offer.committed {
			retire[offer.source] = append(retire[offer.source], offer.part.Sequence)
			retireCount++
		}
	}
	measure("frontier_routing_replay_probe", replayStarted)
	retireCommitted := func() error {
		at := time.Now()
		for source, sequences := range retire {
			if len(sequences) > 0 {
				if err := sources[source].Store.RetireRouting(ctx, sequences); err != nil {
					return err
				}
			}
		}
		measure("frontier_routing_retire", at)
		for _, offer := range offers {
			if !phased || offer.committed || len(inputs) == 0 {
				if c := q.controller.Load(); c != nil {
					q.measureRoutingCompletion(offer.part.Created)
				}
			}
		}
		q.routingCompleted.Add(uint64(retireCount))
		q.signal()
		return nil
	}
	if phased && retireCount > 0 {
		return worked, retireCommitted()
	}
	for _, offer := range offers {
		part := offer.part
		if controller := q.controller.Load(); controller != nil {
			controller.Measure("frontier_routing_age", time.Since(time.Unix(0, part.Created)))
		}
		if offer.committed {
			continue
		}
		if !phased {
			retire[offer.source] = append(retire[offer.source], part.Sequence)
			retireCount++
		}
		part, _, err = cleanRoutingPart(part, func(raw string) bool { return pageBlockedURL(q.options.Policy, raw) })
		if err != nil {
			return worked, err
		}
		inputs = append(inputs, NativeEffects{Identity: offer.identity, AccountURLs: q.nativeURLAccounting.Load(), Edges: part.Edges, Work: part.Work})
	}
	for i := range inputs {
		puts := make([]readyCommand, len(inputs[i].Work))
		for j, w := range inputs[i].Work {
			puts[j] = readyCommand{work: w}
		}
		answer := q.filterPageDiscoveries(ctx, node, puts)
		if answer.err != nil {
			return worked, answer.err
		}
		inputs[i].Work = nil
		for _, put := range answer.puts {
			inputs[i].Work = append(inputs[i].Work, put.work)
		}
	}
	retained := inputs[:0]
	for _, input := range inputs {
		if len(input.Work)+len(input.Edges) == 0 {
			if phased {
				for _, offer := range offers {
					if offer.identity == input.Identity {
						retire[offer.source] = append(retire[offer.source], offer.part.Sequence)
						retireCount++
						break
					}
				}
			}
			continue
		}
		retained = append(retained, input)
	}
	inputs = retained
	coalesceRoutedInputs(inputs)
	for _, input := range inputs {
		for _, work := range input.Work {
			pending = append(pending, readyCommand{work: work})
		}
	}
	measure("frontier_routing_prepare", at)
	at = time.Now()
	elided := q.routingFactsAlreadyDurable(ctx, node, inputs)
	if elided {
		phase = "frontier_routing_noop_pass"
		q.routingFactElisions.Add(int64(len(inputs)))
	} else if len(inputs) > 0 {
		phase = "frontier_routing_native_pass"
		var err error
		if len(inputs) == 1 {
			_, err = sources[node].Store.CommitEffects(ctx, inputs[0])
		} else {
			_, err = sources[node].Store.CommitEffectsBatch(ctx, inputs)
			if errors.Is(err, errNativeEffectsBatchBounds) {
				// A full-size legacy-supported part can have larger prepared
				// indexes than its encoded input. Preserve the single-part path.
				for _, input := range inputs {
					if _, err = sources[node].Store.CommitEffects(ctx, input); err != nil {
						break
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, protection.ErrBlocked) {
				// A late policy change leaves the source durable. The next turn
				// sanitizes against the new policy before offering it again.
				return worked, nil
			}
			return worked, err
		}
	}
	if !elided {
		measure("frontier_routing_target_commit", at)
	}
	if len(pending) > 0 {
		var refs []string
		for _, put := range pending {
			refs = append(refs, put.work.URL, put.work.Source, put.work.Scope)
		}
		err := q.options.Policy.GuardMany(refs, func() error {
			return q.owners[node].call(ctx, readyCommand{kind: "remember_pending", puts: pending}).err
		})
		if err != nil {
			return worked, err
		}
	}

	if phased {
		if len(inputs) == 0 {
			return worked, retireCommitted()
		}
		plan := &routingContinuation{sequences: make([][]uint64, len(sources))}
		for _, offer := range offers {
			plan.sequences[offer.source] = append(plan.sequences[offer.source], offer.part.Sequence)
			plan.created = append(plan.created, offer.part.Created)
		}
		q.routingContinuations[node].Store(plan)
		// Destination effects are durable, or every set-valued effect was
		// independently proven already committed. A later turn retires the
		// source; interruption checks its receipt or proves the facts again.
		q.signalReports()
		return worked, nil
	}
	return worked, retireCommitted()
}

// Only the bounded offered group is coalesced. Independent source receipts and
// all graph edges survive; the best traversal path and normal provenance win.
func coalesceRoutedInputs(inputs []NativeEffects) {
	type position struct{ input, work int }
	seen := map[string]position{}
	for i := range inputs {
		for j, work := range inputs[i].Work {
			if previous, found := seen[work.URL]; found {
				old := &inputs[previous.input].Work[previous.work]
				previousClass := *old
				if betterPath(work, *old) {
					*old = work
				}
				mergeRepeatedClass(old, previousClass, work)
				inputs[i].Work[j] = Work{}
			} else {
				seen[work.URL] = position{i, j}
			}
		}
	}
	for i := range inputs {
		clean := inputs[i].Work[:0]
		for _, work := range inputs[i].Work {
			if work.URL != "" {
				clean = append(clean, work)
			}
		}
		inputs[i].Work = clean
		if len(clean)+len(inputs[i].Edges) == 0 {
			inputs[i].ReceiptOnly = true
		}
	}
}

// At most one bounded, immutable continuation per physical destination. The
// source records and destination receipts remain authoritative across restart.
type routingContinuation struct {
	sequences [][]uint64
	created   []int64
}

func (q *PagedQueue) measureRoutingCompletion(created int64) {
	if c := q.controller.Load(); c != nil {
		age := time.Since(time.Unix(0, created))
		c.Measure("frontier_routing_completion_age", age)
		if created >= q.routingStarted.UnixNano() {
			c.Measure("frontier_routing_fresh_completion_age", age)
		}
	}
}
