package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

func TestNativeLifecycleIndexesPreserveReplayDeadlinesAndReopen(t *testing.T) {
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	ctx := context.Background()
	at := time.Unix(100, 0)
	work := Work{URL: "http://terminal.test/page", Origin: "http://terminal.test", Site: "terminal.test", Depth: 4, Hops: 2, Repeated: true}
	settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: 2 * time.Hour, DedupFor: 24 * time.Hour, RevisitAfter: 3 * time.Hour}
	if err = s.RecordTerminalForMaintenance(ctx, "delivery", work, at, false, settings); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.TerminalMaintenance(ctx, 'r', at.Add(time.Hour), 128); err != nil || len(rows) != 0 {
		t.Fatal("revisit became due early", rows, err)
	}
	for _, clock := range []time.Time{at, at.Add(10 * time.Hour)} {
		if err = s.RecordTerminalForMaintenance(ctx, "delivery", work, clock, false, settings); err != nil {
			t.Fatal(err)
		}
	}
	changed := work
	changed.Depth = 1
	if err = s.RecordTerminalForMaintenance(ctx, "delivery", changed, at, false, settings); err == nil {
		t.Fatal("changed replay accepted")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.TerminalMaintenance(ctx, 'r', at.Add(4*time.Hour), 1)
	if err != nil || len(rows) != 1 || rows[0].CompletedAt != at.UnixNano() || rows[0].RevisitAt != at.Add(3*time.Hour).UnixNano() || rows[0].Work != work {
		t.Fatal("replay/restart changed pending obligation", rows, err)
	}
	if err = s.RecordTerminalForMaintenance(ctx, "older-history", work, at.Add(-time.Second), false, settings); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordTerminalForMaintenance(ctx, "next-delivery", changed, at.Add(5*time.Hour), true, settings); err != nil {
		t.Fatal(err)
	}
	rows, err = s.TerminalMaintenance(ctx, 'r', at.Add(4*time.Hour), 128)
	if err != nil || len(rows) != 0 {
		t.Fatal("obsolete revisit index survived replacement", rows, err)
	}
	rows, err = s.TerminalMaintenance(ctx, 'd', at.Add(8*time.Hour), 128)
	if err != nil || len(rows) != 1 || !rows[0].Failed || rows[0].DetailsUntil != at.Add(7*time.Hour).UnixNano() {
		t.Fatal("failed detail retention changed", rows, err)
	}
	if pending, completed, failed, purged := s.Counts(); pending+completed+failed+purged != 0 {
		t.Fatal("maintenance ledger altered queue counters")
	}
}

func TestNativeLifecyclePermanentRetentionBoundsAndProtection(t *testing.T) {
	policy, root := pageQueueFixture(t)
	s, err := OpenSpineStore(filepath.Join(root, "native"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	work := Work{URL: "http://permanent.test/", Origin: "http://permanent.test", Site: "permanent.test"}
	if err = s.RecordTerminalForMaintenance(ctx, "permanent", work, time.Unix(100, 0), false, LifecyclePolicy{}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []byte{'r', 'd', 'u'} {
		rows, err := s.TerminalMaintenance(ctx, kind, time.Unix(1000000, 0), 128)
		if err != nil || len(rows) != 0 {
			t.Fatal("permanent retention acquired a deadline", rows, err)
		}
	}
	for _, limit := range []int{0, 129} {
		if _, err = s.TerminalMaintenance(ctx, 'r', time.Now(), limit); err == nil {
			t.Fatal("unbounded maintenance accepted")
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.TerminalMaintenance(canceled, 'r', time.Now(), 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = policy.Trigger(work.URL, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err = s.RecordTerminalForMaintenance(ctx, "late", work, time.Now(), false, LifecyclePolicy{}); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("late blocked write accepted", err)
	}
	if err = (LifecyclePolicy{CompletedFor: time.Hour, DedupFor: time.Minute}).Validate(); err == nil {
		t.Fatal("invalid retention relationship accepted")
	}
}

func TestNativeLifecyclePurgeRemovesIndexesAndSanitizesReferences(t *testing.T) {
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	ctx := context.Background()
	at := time.Unix(100, 0)
	settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: time.Hour, DedupFor: 2 * time.Hour, RevisitAfter: time.Hour}
	drop := Work{URL: "http://delete.test/", Origin: "http://delete.test", Site: "delete.test"}
	keep := Work{URL: "http://keep.test/", Origin: "http://keep.test", Site: "keep.test", Source: drop.URL}
	for id, w := range map[string]Work{"drop": drop, "keep": keep} {
		if err = s.RecordTerminalForMaintenance(ctx, id, w, at, false, settings); err != nil {
			t.Fatal(err)
		}
	}
	match := func(raw string) bool { return raw == drop.URL }
	if err = s.cleanLifecycleMetadata(ctx, match, false); err == nil {
		t.Fatal("verification missed retained lifecycle references")
	}
	if _, err = policy.Trigger(drop.URL, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	for replay := 0; replay < 2; replay++ {
		if err = s.cleanLifecycleMetadata(ctx, match, true); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.cleanLifecycleMetadata(ctx, match, false); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []byte{'d', 'u', 'r'} {
		rows, err := s.TerminalMaintenance(ctx, kind, at.Add(3*time.Hour), 128)
		if err != nil || len(rows) != 1 || rows[0].Work.URL != keep.URL || rows[0].Work.Source != "" {
			t.Fatal("purge left target/index/references or lost unrelated state", kind, rows, err)
		}
	}
	if err = s.RecordTerminalForMaintenance(ctx, "late", drop, at.Add(time.Hour), false, settings); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("late terminal write resurrected target", err)
	}
	clean := keep
	clean.Source = ""
	if err = s.RecordTerminalForMaintenance(ctx, "keep", clean, at, false, settings); err != nil {
		t.Fatal("sanitized replay failed", err)
	}
}

func TestNativeLifecycleExpiryPreservesReportCountsAndNewerGenerations(t *testing.T) {
	q, _, _ := receiptExportFixture(t, 1)
	s := q.backends[0].(*SpinePageBackend).Store
	ctx := context.Background()
	at := time.Unix(100, 0)
	work := Work{URL: "http://receipt-site-1.test/page/1", Origin: "http://receipt-site-1.test", Site: "receipt-site-1.test", Source: "http://parent.test/", Depth: 4, Hops: 2}
	settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: time.Hour, DedupFor: 2 * time.Hour}
	before, err := s.readURLCounts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecordTerminalForMaintenance(ctx, "first", work, at, false, settings); err != nil {
		t.Fatal(err)
	}
	due, err := s.TerminalMaintenance(ctx, 'd', at.Add(time.Hour), 1)
	if err != nil || len(due) != 1 {
		t.Fatal(due, err)
	}
	if err = s.ExpireTerminal(ctx, 'd', due[0], at.Add(time.Minute)); err == nil {
		t.Fatal("detail expired before deadline")
	}
	for replay := 0; replay < 2; replay++ {
		if err = s.ExpireTerminal(ctx, 'd', due[0], at.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.RecordTerminalForMaintenance(ctx, "first", work, at, false, settings); err != nil {
		t.Fatal("expired detail replay failed", err)
	}
	due, err = s.TerminalMaintenance(ctx, 'u', at.Add(2*time.Hour), 1)
	if err != nil || len(due) != 1 || !due[0].DetailsExpired || due[0].Work.Source != "" || due[0].Work.Depth != 0 {
		t.Fatal("expired details resurrected", due, err)
	}
	old := due[0]
	if err = s.ExpireTerminal(ctx, 'u', old, at.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	view, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	_, closer, err := view.reader.Get(lifecycleRecordKey(work.URL))
	if err == nil {
		closer.Close()
	}
	view.reader.release()
	if !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("fully expired scheduling metadata retained", err)
	}
	if err = s.RecordTerminalForMaintenance(ctx, "newer", work, at.Add(4*time.Hour), false, settings); err != nil {
		t.Fatal(err)
	}
	if err = s.ExpireTerminal(ctx, 'u', old, at.Add(10*time.Hour)); err != nil {
		t.Fatal(err)
	}
	due, err = s.TerminalMaintenance(ctx, 'u', at.Add(10*time.Hour), 128)
	if err != nil || len(due) != 1 || due[0].Identity != "newer" {
		t.Fatal("stale expiry removed newer generation", due, err)
	}
	after, err := s.readURLCounts(ctx, "")
	if err != nil || before != after {
		t.Fatal("scheduling expiry changed historical report counts", before, after, err)
	}
}

func TestNativeLifecycleFlagSurvivesColdReceiptChangingObservation(t *testing.T) {
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	ctx := context.Background()
	uri := "http://known-lifecycle.test/page"
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "known", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal(err)
	}
	work := Work{URL: uri, Origin: "http://known-lifecycle.test", Site: "known-lifecycle.test"}
	if err = s.RecordTerminalForMaintenance(ctx, "terminal", work, time.Unix(100, 0), true, LifecyclePolicy{}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if s.cold == nil || s.cold.disabled.Load() {
		t.Fatal("cold fixture was not active")
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "new-response", AccountURLs: true, Visited: []string{uri}}); err != nil {
		t.Fatal(err)
	}
	raw, closer, err := s.readGet(nativeURLKey(uri))
	if err != nil {
		t.Fatal(err)
	}
	var receipt nativeURLReceipt
	err = json.Unmarshal(raw, &receipt)
	closer.Close()
	if err != nil || !receipt.Responded || !receipt.LifecycleObserved || s.cold.hits.Load() == 0 {
		t.Fatal("cold observation overwrote primary lifecycle state", receipt, err)
	}
}

func TestLifecycleExpiryBatchCommitsOnceAndRollsBackOnFailure(t *testing.T) {
	policy, root := pageQueueFixture(t)
	s, err := OpenSpineStore(filepath.Join(root, "batch"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	ctx := context.Background()
	at := time.Unix(100, 0)
	settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: time.Hour, DedupFor: 2 * time.Hour}
	for _, path := range []string{"one", "two"} {
		work := Work{URL: "http://batch.test/" + path, Origin: "http://batch.test", Site: "batch.test"}
		if err = s.RecordTerminalForMaintenance(ctx, path, work, at, false, settings); err != nil {
			t.Fatal(err)
		}
	}
	var items []terminalExpiry
	for _, kind := range []byte{'d', 'u'} {
		rows, e := s.TerminalMaintenance(ctx, kind, at.Add(3*time.Hour), 128)
		if e != nil || len(rows) != 2 {
			t.Fatal(rows, e)
		}
		for _, row := range rows {
			items = append(items, terminalExpiry{kind, row})
		}
	}
	commits := 0
	fail := errors.New("synthetic sync failure")
	s.commitBatch = func(*pebble.Batch) error { commits++; return fail }
	if err = s.ExpireTerminals(ctx, items, at.Add(3*time.Hour)); !errors.Is(err, fail) || commits != 1 {
		t.Fatal(err, commits)
	}
	for _, kind := range []byte{'d', 'u'} {
		rows, e := s.TerminalMaintenance(ctx, kind, at.Add(3*time.Hour), 128)
		if e != nil || len(rows) != 2 {
			t.Fatal("uncommitted expiration escaped", rows, e)
		}
	}
	// A failed durable commit poisons the owner; recovery reopens the
	// authoritative database instead of continuing with uncertain storage.
	s.Close()
	s, err = OpenSpineStore(filepath.Join(root, "batch"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	s.commitBatch = func(b *pebble.Batch) error { commits++; return b.Commit(pebble.Sync) }
	if err = s.ExpireTerminals(ctx, items, at.Add(3*time.Hour)); err != nil || commits != 2 {
		t.Fatal(err, commits)
	}
	if err = s.ExpireTerminals(ctx, items, at.Add(3*time.Hour)); err != nil || commits != 2 {
		t.Fatal("replay issued another sync", err, commits)
	}
	for _, kind := range []byte{'d', 'u'} {
		rows, e := s.TerminalMaintenance(ctx, kind, at.Add(3*time.Hour), 128)
		if e != nil || len(rows) != 0 {
			t.Fatal("expiry obligations survived", rows, e)
		}
	}
}
