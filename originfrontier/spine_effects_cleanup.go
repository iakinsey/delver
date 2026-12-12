package originfrontier

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

// Projection inputs are independently bounded. Cold URL receipts and compact
// detector evidence have separate cleanup passes below. Protection purge always
// synchronizes, unlike retirement after a durable receiver acknowledgment.
func (b *SpinePageBackend) CleanupMetadata(ctx context.Context, after uint64, match func(string) bool, remove bool) (cursor uint64, scanned int, done bool, err error) {
	cursor = after
	if after >= 1<<56 || match == nil {
		err = errors.New("invalid spine metadata cursor")
		return
	}
	if err = ctx.Err(); err != nil {
		return
	}
	binding := b.Store.accountingProjection.Load()
	var projectedThrough uint64
	if remove && binding != nil {
		if err = b.Store.policy.WaitWrites(ctx); err != nil {
			return
		}
		var position int64
		position, err = binding.receiver.ReportSourceCheckpoint(ctx, binding.source)
		if err != nil {
			return
		}
		if position < 0 {
			err = errors.New("invalid cleanup projection checkpoint")
			return
		}
		projectedThrough = uint64(position)
	}
	fence := b.Store.policy.WriteFence()
	var refs []string
	writeMatch := match
	if remove {
		writeMatch = func(uri string) bool {
			return match(uri) || errors.Is(b.Store.policy.Check(uri), protection.ErrBlocked)
		}
	}
	process := func(view *spineView, batch *pebble.Batch) error {
		mode, e := b.Store.preparedURLValue(view, []byte("native-url/projected"))
		if e != nil {
			return e
		}
		if len(mode) > 0 && mode[0] == 2 {
			return errors.New("native URL accounting cutover is incomplete; cleanup must retry")
		}
		removals := newURLRemovalBatch(b.Store, view, batch, binding, len(mode) > 0, projectedThrough)
		iter, e := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineKey('e', after+1), UpperBound: spineKey('e', 1<<56)})
		if e != nil {
			return e
		}
		defer iter.Close()
		total := 0
		for iter.First(); iter.Valid() && scanned < 128; iter.Next() {
			if e = ctx.Err(); e != nil {
				return e
			}
			raw := iter.Value()
			if len(iter.Key()) != 9 || len(raw) > maximumPageEventBytes {
				return errors.New("invalid spine projection input")
			}
			if scanned > 0 && total+len(raw) > 8<<20 {
				break
			}
			total += len(raw)
			var row ReportEffect
			if e = json.Unmarshal(raw, &row); e != nil {
				return e
			}
			if !remove {
				if e = validateNativeRepeatedLocations(row.Repeated); e != nil {
					return e
				}
			}
			beforeAccounting := report.SourceReport{AccountURLs: row.AccountURLs, URLChanges: row.URLChanges, Edges: row.Edges, Visited: row.Visited, Record: row.Record}
			removedURIs := map[string]bool{}
			changed := false
			edges := make([]report.URL, 0, len(row.Edges))
			for _, edge := range row.Edges {
				if writeMatch(edge.URI) {
					removedURIs[edge.URI] = true
					changed = true
					continue
				}
				if edge.Origin != "" && protection.References(edge.Origin, writeMatch) {
					edge.Origin = ""
					changed = true
				}
				edges = append(edges, edge)
			}
			row.Edges = edges
			visited := make([]string, 0, len(row.Visited))
			for _, uri := range row.Visited {
				if writeMatch(uri) {
					removedURIs[uri] = true
					changed = true
				} else {
					visited = append(visited, uri)
				}
			}
			row.Visited = visited
			if row.Record != nil {
				record := *row.Record
				if writeMatch(record.URI) {
					removedURIs[record.URI] = true
					row.Record = nil
					changed = true
				} else {
					for _, ref := range []*string{&record.Redirect, &record.Title, &record.Error} {
						if *ref != "" && protection.References(*ref, writeMatch) {
							*ref = ""
							changed = true
						}
					}
					row.Record = &record
				}
			}
			row.URLChanges, e = report.RebaseURLTransitions(beforeAccounting, row.Edges, row.Visited, row.Record)
			if e != nil {
				return e
			}
			var familyChanged bool
			row.Repeated, familyChanged = cleanRepeatedProjection(row.Repeated, writeMatch)
			changed = changed || familyChanged
			var trapChanged bool
			row.Traps, trapChanged, e = report.SanitizeTrapUpdates(row.Traps, writeMatch)
			if e != nil {
				return e
			}
			changed = changed || trapChanged
			if changed {
				if !remove {
					return errors.New("matching spine projection metadata remains")
				}
				// Removing these exact receipts in the SAME transaction as the
				// outbox rewrite pins their projected/unprojected status before a
				// live receiver cursor can advance past the suppressed transitions.
				for uri := range removedURIs {
					if e = removals.removeURI(ctx, uri); e != nil {
						return e
					}
				}
				if len(row.Edges) == 0 && len(row.Visited) == 0 && row.Record == nil && len(row.Repeated) == 0 && len(row.Traps) == 0 && len(row.URLRemovals) == 0 {
					e = batch.Delete(iter.Key(), nil)
				} else {
					var encoded []byte
					encoded, e = json.Marshal(row)
					if e == nil {
						var retained []string
						retained, e = reportEffectWriteReferences(row)
						if e != nil {
							return e
						}
						refs = append(refs, retained...)
						e = batch.Set(iter.Key(), encoded, nil)
					}
				}
				if e != nil {
					return e
				}
			}
			cursor = binary.BigEndian.Uint64(iter.Key()[1:])
			scanned++
			if remove && removals.removed > 0 {
				iter.Next()
				break
			} // one changed event bounds receipt work
		}
		if e = iter.Error(); e != nil {
			return e
		}
		done = !iter.Valid()
		return removals.flush()
	}
	if remove {
		err = b.Store.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
			return b.Store.policy.GuardMany(refs, func() error {
				if err := fence(); err != nil {
					return err
				}
				return commit()
			})
		}, apply: func(v *spineView, batch *pebble.Batch) error { return process(v, batch) }}).err
	} else {
		v, e := b.Store.acquireSpineView(true)
		if e != nil {
			err = e
		} else {
			copy := *v
			copy.accountingWrites = nil
			err = process(&copy, nil)
			v.reader.release()
		}
	}
	if err != nil {
		cursor, scanned, done = after, 0, false
	}
	return
}

// Optional internal capability. Custom worker queues and the ordinary backend
// contract are unchanged; native projection metadata is included in purge and
// verification through the existing queue operation.
type pageMetadataCleanup interface {
	CleanupMetadata(context.Context, uint64, func(string) bool, bool) (uint64, int, bool, error)
}

func (q *PagedQueue) cleanNativeProjection(ctx context.Context, match func(string) bool, remove bool) error {
	// Clear report heads in every shard before scanning pending frames or cold
	// history. A single blocked head otherwise holds unrelated receiver updates
	// behind it until the entire frame scan reaches metadata cleanup.
	for _, backend := range q.backends {
		cleaner, ok := backend.(pageMetadataCleanup)
		if !ok {
			continue
		}
		var cursor uint64
		for {
			next, n, done, e := cleaner.CleanupMetadata(ctx, cursor, match, remove)
			if e != nil {
				return e
			}
			q.noteNativeCleanup(ctx, cleanupProjection, int64(n))
			cursor = next
			if done {
				break
			}
		}
	}
	return nil
}

func (q *PagedQueue) cleanNativeMetadata(ctx context.Context, match func(string) bool, remove bool) error {
	if err := q.cleanNativeProjection(ctx, match, remove); err != nil {
		return err
	}
	return q.cleanNativeColdMetadata(ctx, match, remove)
}

func (q *PagedQueue) cleanNativeColdMetadata(ctx context.Context, match func(string) bool, remove bool) error {
	for _, backend := range q.backends {
		if native, ok := backend.(*SpinePageBackend); ok {
			lifecycleContext := protection.WithCleanupReporter(ctx, func(n int64) { q.noteNativeCleanup(ctx, cleanupSchedulingMetadata, n) })
			if err := native.Store.cleanLifecycleMetadata(lifecycleContext, match, remove); err != nil {
				return err
			}
			evidenceContext := protection.WithCleanupReporter(ctx, func(n int64) { q.noteNativeCleanup(ctx, cleanupEvidence, n) })
			if err := native.Store.CleanupCompactEvidence(evidenceContext, match, remove); err != nil {
				return err
			}
		}
		var cursor uint64

		if native, ok := backend.(*SpinePageBackend); ok {
			cursor = 0
			for {
				next, n, done, e := native.Store.CleanupRouting(ctx, cursor, match, remove)
				if e != nil {
					return e
				}
				q.noteNativeCleanup(ctx, cleanupRouting, int64(n))
				cursor = next
				if done {
					break
				}
			}
		}
	}
	// Cold receipt history is last; it cannot delay another shard's live
	// projection, routing, or detector cleanup.
	for _, backend := range q.backends {
		if native, ok := backend.(*SpinePageBackend); ok {
			// The existing exact host counters and URL hashes can prove a
			// negative without rereading every historical receipt. Positive
			// and unsupported checks retain the ordinary scan below.
			selector, _ := ctx.Value(nativeAccountingSelectorKey{}).(*nativeAccountingSelector)
			started := time.Now()
			possible, err := native.receiptsMayMatch(ctx, selector, func(n int64) { q.noteNativeCleanup(ctx, cleanupReceiptHosts, n) })
			q.cleanupReceiptChecks.Add(1)
			if q.ReadyQueue != nil {
				if controller := q.controller.Load(); controller != nil {
					controller.Measure("frontier_cleanup_receipt_index", time.Since(started))
				}
			}
			if err != nil {
				return err
			}
			if !possible {
				q.cleanupReceiptSkips.Add(1)
				continue
			}
			var cursor []byte
			for {
				next, n, done, err := native.cleanupURLAccountingByKey(ctx, cursor, match, remove)
				if err != nil {
					return err
				}
				q.noteNativeCleanup(ctx, cleanupReceipts, int64(n))
				cursor = next
				if done {
					break
				}
			}
			continue
		}
		var cursor uint64
		if accounting, ok := backend.(interface {
			CleanupURLAccounting(context.Context, uint64, func(string) bool, bool) (uint64, int, bool, error)
		}); ok {
			cursor = 0
			for {
				next, n, done, e := accounting.CleanupURLAccounting(ctx, cursor, match, remove)
				if e != nil {
					return e
				}
				q.noteNativeCleanup(ctx, cleanupReceipts, int64(n))
				cursor = next
				if done {
					break
				}
			}
		}
	}
	return nil
}

func reportEffectWriteReferences(row ReportEffect) ([]string, error) {
	refs := append([]string(nil), row.Visited...)
	for _, edge := range row.Edges {
		refs = append(refs, edge.URI, edge.Origin)
	}
	if row.Record != nil {
		refs = append(refs, row.Record.URI, row.Record.Redirect)
		refs = append(refs, nativeMetadataURLs(row.Record.Title, row.Record.Error)...)
	}
	if err := validateNativeRepeatedLocations(row.Repeated); err != nil {
		return nil, err
	}
	for _, update := range row.Repeated {
		if update.Host != nil {
			refs = append(refs, update.Host.URI)
			refs = append(refs, nativeMetadataURLs(update.Host.Reason)...)
		}
		for _, host := range update.Hosts {
			refs = append(refs, host.URI)
			refs = append(refs, nativeMetadataURLs(host.Reason)...)
		}
		for _, family := range update.Families {
			refs = append(refs, family.Representative)
		}
	}
	_, trapRefs, err := report.PrepareTrapUpdates(nil, row.Traps)
	if err != nil {
		return nil, err
	}
	return append(refs, trapRefs...), nil
}

// Family membership never propagates a restricted-content block. Remove a
// forbidden representative or observation and clear only the derived family
// association of otherwise eligible hosts in that update.
func cleanRepeatedProjection(updates []repetition.Update, match func(string) bool) ([]repetition.Update, bool) {
	changed := false
	out := make([]repetition.Update, 0, len(updates))
	removed := map[string]bool{}
	for _, update := range updates {
		for _, family := range update.Families {
			if family.Representative != "" && match(family.Representative) {
				removed[family.ID] = true
			}
		}
	}
	for _, update := range updates {
		families := make([]repetition.Family, 0, len(update.Families))
		for _, family := range update.Families {
			if removed[family.ID] {
				changed = true
				continue
			}
			families = append(families, family)
		}
		update.Families = families
		cleanHost := func(host repetition.Host) (repetition.Host, bool) {
			if host.URI != "" && match(host.URI) {
				changed = true
				return host, false
			}
			if removed[host.Family] {
				host.Family = ""
				host.FamilyObservations = 0
				host.Dominance = 0
				host.Reason = "unclassified"
				changed = true
			}
			if protection.References(host.Reason, match) {
				host.Reason = ""
				changed = true
			}
			return host, true
		}
		hosts := make([]repetition.Host, 0, len(update.Hosts))
		for _, host := range update.Hosts {
			if clean, keep := cleanHost(host); keep {
				hosts = append(hosts, clean)
			}
		}
		update.Hosts = hosts
		if update.Host != nil {
			if clean, keep := cleanHost(*update.Host); keep {
				update.Host = &clean
			} else {
				update.Host = nil
			}
		}
		if len(update.Families)+len(update.Hosts) > 0 || update.Host != nil {
			out = append(out, update)
		}
	}
	return out, changed
}
