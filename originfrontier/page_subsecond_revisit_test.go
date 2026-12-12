package originfrontier

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestSubsecondRevisitDoesNotLoseNextObligationWhenLatencyFalls(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := LifecyclePolicy{RevisitAfter: 30 * time.Millisecond}
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, Lifecycle: &settings, NativeURLAccounting: true, NativeSourceRouting: true}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	store := q.backends[0].(*SpinePageBackend).Store
	base := time.Unix(100, 0)
	observation := func(id string, queued int64, elapsed int64) *TerminalObservation {
		t.Helper()
		a := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://subsecond.test/", RequestID: types.UUID(id), QueuedAt: queued}, Timestamp: 100, ElapsedTimeMs: elapsed}}
		out, err := q.terminalObservation(ctx, a, false)
		if err != nil || out == nil {
			t.Fatal(out, err)
		}
		return out
	}
	commit := func(id string, obs *TerminalObservation, clock time.Time) {
		t.Helper()
		store.clockNow = func() time.Time { return clock }
		_, err := store.CommitEffects(ctx, NativeEffects{Identity: id, AccountURLs: true, Record: &report.SavedRecord{Key: id, URI: obs.Work.URL, Timestamp: 100, Outcome: "success", Status: 200}, Terminal: obs})
		if err != nil {
			t.Fatal(err)
		}
	}
	first := observation("request-one", base.Add(100*time.Millisecond).UnixNano(), 5)
	commit("first", first, base.Add(110*time.Millisecond))
	due, err := store.TerminalMaintenance(ctx, 'r', base.Add(150*time.Millisecond), 1)
	if err != nil || len(due) != 1 {
		t.Fatal(due, err)
	}
	sequence := store.view.Load().Next
	if yes, err := store.ScheduleTerminalRevisit(ctx, due[0], base.Add(150*time.Millisecond)); err != nil || !yes {
		t.Fatal(yes, err)
	}
	if err = store.Complete(ctx, sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	second := observation("request-two", due[0].RevisitAt, 1)
	commit("second", second, base.Add(180*time.Millisecond))
	next, err := store.TerminalMaintenance(ctx, 'r', base.Add(time.Second), 1)
	if err != nil || len(next) != 1 || next[0].Identity != "second" {
		t.Fatalf("lower latency made a newer visit look older and lost its next revisit: first_at=%d second_at=%d next=%v error=%v", first.At, second.At, next, err)
	}
	// A historical record inside the same second must still stay older than a
	// legacy terminal whose completion timestamp predates this precision repair.
	legacy := observation("legacy-newer", base.Add(500*time.Millisecond).UnixNano(), 1)
	legacy.At = base.Add(time.Millisecond).UnixNano()
	legacy.Work.URL = "http://legacy-time.test/"
	legacy.Work.Origin = "http://legacy-time.test"
	legacy.Work.Site = "legacy-time.test"
	commit("legacy-newer", legacy, base.Add(600*time.Millisecond))
	older := observation("older-history", base.Add(200*time.Millisecond).UnixNano(), 1)
	older.Work.URL, older.Work.Origin, older.Work.Site = legacy.Work.URL, legacy.Work.Origin, legacy.Work.Site
	commit("older-history", older, base.Add(700*time.Millisecond))
	rows, err := store.TerminalMaintenance(ctx, 'r', base.Add(time.Second), 8)
	var found bool
	for _, row := range rows {
		if row.Work.URL == legacy.Work.URL {
			found = row.Identity == "legacy-newer"
		}
	}
	if err != nil || !found {
		t.Fatal("older history overrode the newer legacy request", rows, err)
	}
}
