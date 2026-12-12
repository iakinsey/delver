package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
)

func TestTerminalRestoreExportPreservesClockPriorityAndActiveOwnership(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: 2 * time.Hour, DedupFor: 3 * time.Hour, RevisitAfter: 4 * time.Hour}
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	s := q.backends[0].(*SpinePageBackend).Store
	at := time.Now().Add(-time.Minute)
	first := Work{URL: "http://a.test/page", Origin: "http://a.test", Site: "a.test", Depth: 4, Hops: 2, Repeated: true, RequestID: "original", QueuedAt: 123}
	second := Work{URL: "http://b.test/page", Origin: "http://b.test", Site: "b.test", Depth: 5, Hops: 3}
	for n, w := range []Work{first, second} {
		if err = s.RecordTerminalForMaintenance(ctx, []string{"one", "two"}[n], w, at, n == 1, settings); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.Append(ctx, "active", []Work{second}); err != nil {
		t.Fatal(err)
	}
	reader, err := q.OpenTerminalRestoreSnapshot(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	page, err := reader.NextPage(ctx, 1)
	if err != nil || page.Scanned != 1 || len(page.Rows) != 1 || page.Done {
		t.Fatal(page, err)
	}
	cursor := page.Cursor
	next, err := reader.NextPage(ctx, 1)
	if err != nil || next.Scanned != 1 || len(next.Rows) != 1 {
		t.Fatal(next, err)
	}
	if err = reader.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err = q.OpenTerminalRestoreSnapshot(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	replay, err := reader.NextPage(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(next)
	after, _ := json.Marshal(replay)
	if string(before) != string(after) {
		t.Fatal("seek/resume generated timestamps or identities", string(before), string(after))
	}
	rows := map[string]frontier.NativeTerminalRestore{}
	rows[page.Rows[0].Request.URI] = page.Rows[0]
	rows[next.Rows[0].Request.URI] = next.Rows[0]
	a, b := rows[first.URL], rows[second.URL]
	if a.RetentionFrom != at.UnixNano() || a.Request.RequestID != "original" || a.Request.QueuedAt != 123 || !a.Repeated || a.NormalPinned || a.Active || a.FutureDue != at.Add(4*time.Hour).UnixNano() {
		t.Fatal("completed state changed during export", a)
	}
	if !b.Active || !b.Failed || b.Request.RequestID != "" || b.Request.QueuedAt != 0 {
		t.Fatal("active/unknown metadata was invented or lost", b)
	}
}

func TestTerminalRestoreExportRejectsChangedSourceSnapshot(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := LifecyclePolicy{RevisitAfter: time.Hour}
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	s := q.backends[0].(*SpinePageBackend).Store
	reader, err := q.OpenTerminalRestoreSnapshot(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	work := Work{URL: "http://new.test/", Origin: "http://new.test", Site: "new.test"}
	if err = s.RecordTerminalForMaintenance(ctx, "new", work, time.Now(), false, settings); err != nil {
		t.Fatal(err)
	}
	if _, err = reader.NextPage(ctx, 128); err == nil {
		t.Fatal("terminal restore mixed source generations")
	}
}

func TestTerminalRestoreRoundTripAcrossPhysicalShards(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: 2 * time.Hour, DedupFor: 3 * time.Hour, RevisitAfter: 4 * time.Hour}
			q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}, shards)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			anchor := time.Now().Add(-time.Minute)
			expected := map[string]Work{}
			for n := 0; n < 16; n++ {
				uri := fmt.Sprintf("http://site-%d.test/page", n)
				w := Work{URL: uri, Origin: fmt.Sprintf("http://site-%d.test", n), Site: fmt.Sprintf("site-%d.test", n), Depth: n, Hops: n / 2, RequestID: fmt.Sprintf("request-%d", n), QueuedAt: int64(n + 1), Repeated: n%2 == 0}
				var owner *SpineStore
				for _, backend := range q.backends {
					s := backend.(*SpinePageBackend).Store
					if s.buckets[readyBucket(w.Site, 4096)] {
						owner = s
						break
					}
				}
				if owner == nil {
					t.Fatal("missing owner")
				}
				if err = owner.RecordTerminalForMaintenance(ctx, fmt.Sprintf("terminal-%d", n), w, anchor, n%3 == 0, settings); err != nil {
					t.Fatal(err)
				}
				expected[uri] = w
			}
			params := frontier.StoreParams{Path: filepath.Join(root, "legacy"), Retention: frontier.Retention{CompletedFor: frontier.Lifetime(time.Hour), FailedFor: frontier.Lifetime(2 * time.Hour), DedupFor: frontier.Lifetime(3 * time.Hour), CleanupInterval: frontier.Lifetime(time.Minute), CleanupBatchSize: 128}, RevisitAfter: frontier.Lifetime(4 * time.Hour)}
			initial, err := frontier.OpenStore(params)
			if err != nil {
				t.Fatal(err)
			}
			if err = initial.Close(); err != nil {
				t.Fatal(err)
			}
			source, err := frontier.OpenMigrationSource(params)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			reader, err := q.OpenTerminalRestoreSnapshot(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			seen := 0
			for pageNo := 0; ; pageNo++ {
				page, e := reader.NextPage(ctx, 3)
				if e != nil {
					t.Fatal(e)
				}
				if len(page.Rows) > 0 {
					for replay := 0; replay < 2; replay++ {
						if e = source.RestoreNativeTerminals(ctx, "round-trip", fmt.Sprint(pageNo), page.Rows); e != nil {
							t.Fatal(e)
						}
					}
				}
				seen += len(page.Rows)
				if page.Done {
					break
				}
			}
			if err = reader.Close(); err != nil {
				t.Fatal(err)
			}
			if seen != len(expected) {
				t.Fatal("lost terminal rows", seen)
			}
			source.SetProtection(policy)
			interrupted := errors.New("lost operation checkpoint")
			if e := q.RestoreLegacyTerminals(ctx, "operation-phase", source, "", func(string, int64) error { return interrupted }); !errors.Is(e, interrupted) {
				t.Fatal("interrupted lifecycle phase lost its error", e)
			}
			var phaseSeen int64
			if e := q.RestoreLegacyTerminals(ctx, "operation-phase", source, "", func(_ string, n int64) error { phaseSeen += n; return nil }); e != nil || phaseSeen != int64(len(expected)) {
				t.Fatal("lifecycle phase replay lost records", phaseSeen, e)
			}
			primaries, err := source.ReadPrimaryMigrationPage(ctx, "", 128)
			if err != nil {
				t.Fatal(err)
			}
			if len(primaries.Records) != len(expected) {
				t.Fatal("missing restored primary", len(primaries.Records))
			}
			for _, row := range primaries.Records {
				c := row.Candidate
				w, ok := expected[c.Request.URI]
				if !ok || string(c.Request.RequestID) != w.RequestID || c.Request.Depth != w.Depth || c.Request.Hops != w.Hops || c.Terminal != anchor.UnixNano() || c.Repeated != w.Repeated {
					t.Fatal("terminal metadata changed", c, w)
				}
			}
			future, err := source.ReadRevisitMigrationPage(ctx, "", 128)
			if err != nil {
				t.Fatal(err)
			}
			if len(future.Records) != len(expected) {
				t.Fatal("missing future obligation", len(future.Records))
			}
			for _, row := range future.Records {
				w := expected[row.Request.URI]
				// Legacy scheduling recomputes class from the restored detector evidence.
				// This fixture leaves that detector off; the exported class itself is
				// asserted above and is retained in the primary scheduling record.
				if row.Due != anchor.Add(4*time.Hour).UnixNano() || string(row.Request.RequestID) != w.RequestID {
					t.Fatal("future metadata changed", row, w)
				}
			}
		})
	}
}
