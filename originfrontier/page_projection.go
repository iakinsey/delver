package originfrontier

import (
	"context"
	"errors"
	"time"

	"github.com/iakinsey/delver/report"
)

// NativeReportSources belongs to this queue's existing physical ownership
// manifest. Stable shard IDs survive movement; paths and fencing tokens do not
// become source identities or appear in reports.
func (q *PagedQueue) NativeReportSources() ([]SpineReportSource, error) {
	if q.options.Layout == nil || len(q.backends) < 1 || len(q.backends) > 8 || len(q.options.Layout.Shards) != len(q.backends) {
		return nil, errors.New("native projection requires a durable ownership manifest")
	}
	sources := make([]SpineReportSource, len(q.backends))
	for i, backend := range q.backends {
		native, ok := backend.(*SpinePageBackend)
		if !ok {
			return nil, errors.New("native projection requires native spine owners")
		}
		sources[i] = SpineReportSource{Store: native.Store, Source: "spine/" + q.options.Layout.Shards[i].ID}
	}
	return sources, nil
}

func (q *PagedQueue) BindReportProjection(receiver *report.Store) error {
	return q.BindReportProjectionContext(context.Background(), receiver)
}

// Startup must publish deferred raw edges before a nonzero incoming-link purge
// depth can use the graph. This runs before workers start, with startup cancellation.
func (q *PagedQueue) BindReportProjectionContext(ctx context.Context, receiver *report.Store) error {
	return q.bindReportProjectionContext(ctx, receiver, true)
}

// Closed-run cleanup must bind its accounting ledger before removing blocked
// outbox records. It cannot first publish those same blocked records to satisfy
// a startup graph barrier. Execution constructors always use the public startup
// binding above; the cleanup resource rejects Start.
func (q *PagedQueue) BindCleanupReportProjectionContext(ctx context.Context, receiver *report.Store) error {
	if q.started.Load() {
		return errors.New("cleanup binding requires an inactive queue")
	}
	return q.bindReportProjectionContext(ctx, receiver, false)
}

func (q *PagedQueue) bindReportProjectionContext(ctx context.Context, receiver *report.Store, publishRawGraph bool) error {
	if receiver == nil {
		return errors.New("durable native report receiver required")
	}
	if q.options.NativeSourceRouting && !q.options.NativeURLAccounting {
		return errors.New("source routing requires native URL accounting")
	}
	active, err := receiver.NativeURLAccountingActive(ctx)
	if err != nil {
		return err
	}
	if active && !q.options.NativeURLAccounting {
		return errors.New("native URL accounting is active; legacy fixture cannot resume")
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		return e
	}
	for _, source := range sources {
		if e := source.Store.bindURLAccountingProjection(receiver, source.Source); e != nil {
			return e
		}
	}
	if old := q.reportReceiver.Load(); old != nil && old != receiver {
		return errors.New("native report receiver is already bound")
	}
	receiver.SetProtection(q.options.Policy)
	if !q.reportReceiver.CompareAndSwap(nil, receiver) && q.reportReceiver.Load() != receiver {
		return errors.New("native report receiver binding conflict")
	}
	if q.options.NativeURLAccounting {
		if err := q.prepareNativeURLAccounting(ctx, receiver, sources); err != nil {
			return err
		}
	}
	if q.options.SynchronousGraph && publishRawGraph {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			debt, err := q.ProjectReports(ctx)
			if err != nil {
				return err
			}
			if debt == 0 {
				break
			}
		}
	}
	return nil
}

// An ordinary maintenance worker invokes one bounded pass. Refill and fetch
// delivery do not wait on report IO, and the durable source retains unfinished
// projection input. No additional scheduler or background manager is created.
func (q *PagedQueue) ProjectReports(ctx context.Context) (uint64, error) {
	ctx, finish := q.observeReportPass(ctx)
	defer finish()
	if q.pageClosing.Load() {
		return 0, ErrClosed
	}
	receiver := q.reportReceiver.Load()
	if receiver == nil {
		return 0, errors.New("native report receiver is not bound")
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		return 0, e
	}
	turn := q.reportTurn.Add(1) - 1
	at := int(turn/2) % len(sources)
	ordered := append(append(make([]SpineReportSource, 0, len(sources)), sources[at:]...), sources[:at]...)
	// Alternate durable removal and ordinary projection turns. A long purge
	// cannot starve live reports; source order also rotates across shards.
	if !q.routingDedicated.Load() && turn%3 == 0 && q.routingDebt() > 0 {
		before := q.routingCompleted.Load()
		debt, err := q.routeDiscoveryPassPhased(ctx, sources)
		if debt > 0 && q.routingCompleted.Load() > before {
			q.signalReports()
		}
		for _, source := range sources {
			receiverLag, retirementLag := source.Store.reportProjectionLag()
			debt += receiverLag + retirementLag
			if receiverLag > 0 && !q.projectionBusy.Load() {
				q.signalReports()
			}
		}
		return debt, err
	}
	// Only the derived SQL projection has one writer. Other maintenance
	// deliveries can service independent destination owners while it waits.
	if !q.projectionBusy.CompareAndSwap(false, true) {
		if !q.routingDedicated.Load() && q.routingDebt() > 0 {
			debt, err := q.routeDiscoveryPassPhased(ctx, sources)
			return max(uint64(1), debt), err
		}
		return 1, nil // another delivery still owns projection/retirement work
	}
	defer q.projectionBusy.Store(false)
	if turn%3 == 1 {
		for _, source := range ordered {
			head, err := source.Store.urlRemovalHead(ctx)
			if err != nil {
				return 0, err
			}
			binding := source.Store.accountingProjection.Load()
			if head > 0 && binding != nil {
				after, err := receiver.ReportSourceCheckpoint(ctx, binding.source+"/url-removals")
				if err != nil {
					return 0, err
				}
				retired, err := source.Store.urlRemovalRetired(ctx)
				if err != nil {
					return 0, err
				}
				if uint64(after) < head || retired < head {
					markNativeProjectionActive(ctx)
					debt, err := source.Store.projectURLRemovalPass(ctx)
					q.signalReports()
					return debt, err
				}
			}
		}
	}
	var observe func(string, time.Duration)
	if c := q.controller.Load(); c != nil {
		observe = c.Measure
	}
	debt, e := projectReportSourcesPass(ctx, receiver, ordered, observe)
	// Reclamation-only debt is polled at the existing maintenance cadence; it
	// must not spin the worker while the shard is completing foreground writes.
	unapplied := false
	for _, source := range sources {
		unapplied = unapplied || source.Store.view.Load().Next-1 > source.Store.projectionReceivedSequence.Load()
	}
	if e == nil && unapplied {
		q.signalReports()
	}
	routing := q.routingDebt()
	if routing > 0 {
		if q.routingDedicated.Load() {
			q.signalRouting()
		} else {
			q.signalReports()
		}
	}
	return debt + routing, e
}

func (q *PagedQueue) ReportWakeup() <-chan struct{} { return q.reportWake }
func (q *PagedQueue) signalReports() {
	q.signalRouting()
	select {
	case q.reportWake <- struct{}{}:
	default:
	}
}

// Performance adds bounded native counters to the existing queue diagnostics.
// No history is scanned, and metrics do not enter the owner command mailboxes.
func (q *PagedQueue) Performance() map[string]int64 {
	out := q.ReadyQueue.Performance()
	out["native_lifecycle_unavailable_observations"] = q.lifecycleUnavailable.Load()
	if q.options.Layout != nil {
		out["native_cache_budget_bytes"] = int64(q.options.Layout.CacheMiB) << 20
		out["cache_capacity_bytes"] = out["native_cache_budget_bytes"]
	}
	out["native_sql_checkpoint_passes"] = q.checkpointPasses.Load()
	out["native_sql_checkpoint_busy"] = q.checkpointBusy.Load()
	out["native_sql_checkpoint_frames"] = q.checkpointFrames.Load()
	out["native_sql_checkpoint_applied_frames"] = q.checkpointApplied.Load()
	out["native_cleanup_receipt_index_checks"] = q.cleanupReceiptChecks.Load()
	out["native_cleanup_receipt_index_skips"] = q.cleanupReceiptSkips.Load()
	out["native_history_receipt_lookups"] = q.historyLookups.Load()
	out["native_history_receipt_missing"] = q.historyMissing.Load()
	out["native_history_visited_suppressed"] = q.historyHits.Load()
	for i, name := range []string{"frames", "projection", "evidence", "routing", "receipts", "receipt_hosts", "scheduling_metadata"} {
		out["native_cleanup_"+name+"_records"] = q.cleanupRecords[i].Load()
	}
	if receiver := q.reportReceiver.Load(); receiver != nil {
		for key, value := range receiver.CommitPerformance() {
			out[key] = value
		}
	}
	if q.routingDedicated.Load() {
		out["native_routing_dedicated"] = 1
	}
	out["native_routing_pending_parts"] = int64(q.routingDebt())
	for node := range q.routingContinuations {
		if plan := q.routingContinuations[node].Load(); plan != nil {
			out["native_routing_continuations"] += int64(len(plan.created))
		}
	}
	out["native_routing_completed_parts"] = int64(q.routingCompleted.Load())
	out["native_routing_budget_fallbacks"] = int64(q.routingBudgetFallbacks.Load())
	out["native_routing_fact_candidates"] = q.routingFactCandidates.Load()
	out["native_routing_fact_elided_parts"] = q.routingFactElisions.Load()
	out["native_routing_fact_uri_probes"] = q.routingFactURIProbes.Load()
	out["native_routing_fact_unavailable"] = q.routingFactUnavailable.Load()
	out["native_family_reconciliation_observations"] = int64(q.repeatedCompleted.Load())
	out["native_family_reconciliation_waiting_source"] = int64(q.repeatedWaitSource.Load())
	out["native_family_reconciliation_lookup_reuses"] = int64(q.repeatedLookupReuses.Load())
	if q.options.NativeSourceRouting {
		out["native_source_routing"] = 1
	}
	if q.nativeURLAccounting.Load() {
		out["native_url_accounting"] = 1
	}
	for _, backend := range q.backends {
		native, ok := backend.(*SpinePageBackend)
		if !ok {
			continue
		}
		s := native.Store
		s.nativePolicyGate.addMetrics(out, "native_policy_gate_")
		s.nativePolicyRelease.addMetrics(out, "native_policy_release_")
		out["native_cold_load_failures"] += s.coldLoadFailures.Load()
		if c := s.cold; c != nil {
			c.readTiming.addMetrics(out, "native_cold_read_")
			c.policyTiming.addMetrics(out, "native_cold_policy_")
			out["native_cold_hits"] += c.hits.Load()
			out["native_cold_misses"] += c.misses.Load()
			out["native_cold_dirty_reads"] += c.dirtyReads.Load()
			out["native_cold_failures"] += c.failures.Load()
			out["native_cold_dirty_bits"] += c.markedBits.Load()
			out["native_cold_filter_bytes"] += int64(len(c.dirty) * 8)
			out["native_cold_reader_bytes"] += coldReaderBudget
			out["native_cold_reader_fallbacks"] += c.readFallbacks.Load()
			if !c.disabled.Load() {
				out["native_cold_active_shards"]++
			}
			if c.positiveOnly.Load() {
				out["native_cold_positive_only_shards"]++
			}
		}
		view := s.view.Load()
		out["native_routing_tracked_pending_work"] += int64(view.RoutingWork)
		out["native_routing_tracked_pending_edges"] += int64(view.RoutingEdges)
		out["native_routing_untracked_parts"] += int64(view.RoutingRecords - view.RoutingTracked)
		s.commitDetails.addMetrics(out)
		s.readDetails.addMetrics(out)
		addNativeWALMetrics(out, s.db.Metrics())
		if directory := s.view.Load().repeatedLookup; directory != nil {
			out["native_repeated_directory_shards"]++
			out["native_repeated_directory_bytes"] += directory.used
			out["native_repeated_directory_budget"] += directory.budget
		}
		out["native_routing_index_seeks"] += s.routingIndexSeeks.Load()
		out["native_routing_parts_decoded"] += s.routingPartsDecoded.Load()
		out["native_retirement_pending_age_ns"] = max(out["native_retirement_pending_age_ns"], s.retirementPendingAge().Nanoseconds())
		receiverLag, retirementLag := s.reportProjectionLag()
		out["native_projection_receiver_sequence_lag"] += int64(receiverLag)
		out["native_projection_retirement_sequence_lag"] += int64(retirementLag)
		out["native_input_attempts"] += s.nativeInputAttempts.Load()
		out["native_input_rows"] += s.nativeInputRows.Load()
		out["native_input_work"] += s.nativeInputWork.Load()
		out["native_sync_commits"] += s.syncCommits.Load()
		out["native_sync_over_200ms"] += s.syncOver200ms.Load()
		out["native_gc_commits"] += s.retirementCommits.Load()
		out["native_commit_ns"] += s.commitNS.Load()
		out["native_owner_wait_ns"] += s.waitNS.Load()
		out["native_prepare_ns"] += s.prepareNS.Load()
		out["native_group_members"] += s.nativeGroupMembers.Load()
		out["native_group_work_bound"] += s.nativeGroupWorkBound.Load()
		out["native_group_rows_bound"] += s.nativeGroupRowsBound.Load()
		out["native_group_byte_bound"] += s.nativeGroupByteBound.Load()
		out["native_delivery_group_members"] += s.deliveryGroupMembers.Load()
		out["native_source_analysis_combined_commits"] += s.sourceAnalysisCombined.Load()
		out["native_source_analysis_budget_fallbacks"] += s.sourceAnalysisBudgetFallbacks.Load()
		out["native_completion_group_members"] += s.completionGroupMembers.Load()
		out["native_projection_noop_passes"] += s.projectionNoopPasses.Load()
		out["native_projection_receiver_calls"] += s.projectionReceiverCalls.Load()
		out["native_projection_cursor_only_calls"] += s.projectionCursorOnlyCalls.Load()
		out["native_projection_offered_rows"] += s.projectionOfferedRows.Load()
		out["native_projection_offered_events"] += s.projectionOfferedEvents.Load()
		out["native_projection_decode_attempts"] += s.projectionDecodeAttempts.Load()
		out["native_projection_decoded_rows"] += s.projectionDecodedRows.Load()
		out["native_projection_decoded_bytes"] += s.projectionDecodedBytes.Load()
		out["native_projection_cursor_ns"] += s.projectionCursorNS.Load()
		out["native_projection_read_ns"] += s.projectionReadNS.Load()
		out["native_projection_write_ns"] += s.projectionWriteNS.Load()
		out["native_projection_retire_ns"] += s.projectionRetireNS.Load()
	}
	return out
}
