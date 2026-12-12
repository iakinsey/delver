package originfrontier

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestFutureRevisitImportRetainsUnavailableHistoryAndOriginalDueAcrossSettings(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	settings := LifecyclePolicy{RevisitAfter: time.Hour}
	if err = s.ConfigureLifecycle(ctx, settings); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 0)
	due := at.Add(2 * time.Hour)
	work := Work{URL: "http://future.test/page", Origin: "http://future.test", Site: "future.test", Depth: 4, Hops: 2, Source: "http://source.test/", Scope: "http://future.test/", Repeated: true, RequestID: "old-request"}
	input := []legacyFutureRevisit{{Work: work, Due: due.UnixNano(), Origins: []int64{7, 13}, NormalPinned: true}}
	for n := 0; n < 2; n++ {
		if err = s.importFutureRevisits(ctx, "legacy-page", input); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.TerminalMaintenance(ctx, 'r', due.Add(-time.Second), 128)
	if err != nil || len(rows) != 0 {
		t.Fatal("future visit admitted early", rows, err)
	}
	rows, err = s.TerminalMaintenance(ctx, 'r', due, 128)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if !rows[0].FutureOnly || rows[0].CompletedAt != 0 || rows[0].DetailsUntil != 0 || rows[0].DedupUntil != 0 || rows[0].Work.Repeated {
		t.Fatal("import fabricated completion or lost normal provenance", rows[0])
	}
	// Disabling periodic visits preserves the independently retained obligation;
	// re-enabling does not invent a new date using nonexistent completion time.
	for _, duration := range []time.Duration{0, 3 * time.Hour} {
		if err = s.ConfigureLifecycle(ctx, LifecyclePolicy{RevisitAfter: duration}); err != nil {
			t.Fatal(err)
		}
		for n := 0; n < 3; n++ {
			_, done, e := s.ReconcileLifecyclePolicy(ctx, 128)
			if e != nil {
				t.Fatal(e)
			}
			if done {
				break
			}
		}
		rows, err = s.TerminalMaintenance(ctx, 'r', due, 128)
		want := 0
		if duration > 0 {
			want = 1
		}
		if err != nil || len(rows) != want {
			t.Fatal("periodic setting ignored", len(rows), want, err)
		}
		if duration > 0 && rows[0].RevisitAt != due.UnixNano() {
			t.Fatal("imported due time changed", rows[0])
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	rows, err = s.TerminalMaintenance(ctx, 'r', due, 128)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	for n := 0; n < 2; n++ {
		yes, e := s.ScheduleTerminalRevisit(ctx, rows[0], due)
		if e != nil || yes != (n == 0) {
			t.Fatal("future revisit duplicated on replay", yes, e)
		}
	}
	frame, err := s.Frame(ctx, 1)
	if err != nil || len(frame.Work) != 1 {
		t.Fatal(frame, err)
	}
	next := frame.Work[0]
	var metadata readyRequestMetadata
	if err = json.Unmarshal([]byte(next.Extra), &metadata); err != nil {
		t.Fatal(err)
	}
	if next.Repeated || next.Depth != 4 || next.Hops != 2 || next.Scope != work.Scope || len(metadata.SourceOrigins) != 2 || metadata.SourceOrigins[0] != 7 || metadata.SourceOrigins[1] != 13 {
		t.Fatal("future delivery lost path or source identities", next, metadata)
	}
	if pending, _, _, _ := s.Counts(); pending != 1 {
		t.Fatal("future revisit lost or duplicated", pending)
	}
}

func TestFutureRevisitDuplicatesMergeProvenanceAndPreferEarliestDueAndBetterPath(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	s, err := OpenSpineStore(filepath.Join(root, "native"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.ConfigureLifecycle(ctx, LifecyclePolicy{RevisitAfter: time.Hour}); err != nil {
		t.Fatal(err)
	}
	work := Work{URL: "http://future.test/page", Origin: "http://future.test", Site: "future.test", Depth: 5, Hops: 3, Repeated: true}
	due := time.Unix(1000, 0)
	first := legacyFutureRevisit{Work: work, Due: due.UnixNano(), Origins: []int64{7, 13}}
	if err = s.importFutureRevisits(ctx, "first", []legacyFutureRevisit{first}); err != nil {
		t.Fatal(err)
	}
	later := first
	later.Due = due.Add(time.Hour).UnixNano()
	later.Origins = []int64{13, 17}
	later.Work.Depth = 1
	later.Work.Hops = 1
	later.NormalPinned = true
	for n := 0; n < 2; n++ {
		if err = s.importFutureRevisits(ctx, "later", []legacyFutureRevisit{later}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.TerminalMaintenance(ctx, 'r', due, 128)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	row := rows[0]
	if row.RevisitAt != first.Due || row.Work.Depth != 1 || row.Work.Hops != 1 || row.Work.Repeated || len(row.ImportedOrigins) != 3 || row.ImportedOrigins[2] != 17 {
		t.Fatal("later duplicate lost normal provenance, source receipts, path, or earlier deadline", row)
	}
	later.Work.Depth = 0
	if err = s.importFutureRevisits(ctx, "later", []legacyFutureRevisit{later}); err == nil {
		t.Fatal("changed replay accepted")
	}
}
