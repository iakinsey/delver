package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestLifecyclePolicyReconciliationResumesAndFencesStaleExpiry(t *testing.T) {
	ctx := context.Background()
	protection, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, protection)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	old := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: time.Hour, DedupFor: 2 * time.Hour, RevisitAfter: time.Hour}
	if err = s.ConfigureLifecycle(ctx, old); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(100, 0)
	for i := 0; i < 5; i++ {
		w := Work{URL: fmt.Sprintf("http://policy.test/%d", i), Origin: "http://policy.test", Site: "policy.test", Depth: 3}
		if err = s.RecordTerminalForMaintenance(ctx, fmt.Sprint(i), w, at, false, old); err != nil {
			t.Fatal(err)
		}
	}
	stale, err := s.TerminalMaintenance(ctx, 'd', at.Add(10*time.Hour), 128)
	if err != nil || len(stale) != 5 {
		t.Fatal(stale, err)
	}
	next := LifecyclePolicy{CompletedFor: 3 * time.Hour, FailedFor: 3 * time.Hour, DedupFor: 4 * time.Hour}
	if err = s.ConfigureLifecycle(ctx, next); err != nil {
		t.Fatal(err)
	}
	if err = s.ExpireTerminal(ctx, 'd', stale[0], at.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if rows, e := s.TerminalMaintenance(ctx, 'd', at.Add(10*time.Hour), 128); e != nil || len(rows) != 0 {
		t.Fatal("stale deadlines remained active", rows, e)
	}
	n, done, err := s.ReconcileLifecyclePolicy(ctx, 2)
	if err != nil || done || n != 2 {
		t.Fatal(n, done, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, protection)
	if err != nil {
		t.Fatal(err)
	}
	n, done, err = s.ReconcileLifecyclePolicy(ctx, 2)
	if err != nil || done || n != 2 {
		t.Fatal(n, done, err)
	}
	n, done, err = s.ReconcileLifecyclePolicy(ctx, 2)
	if err != nil || !done || n != 1 {
		t.Fatal(n, done, err)
	}
	rows, err := s.TerminalMaintenance(ctx, 'd', at.Add(10*time.Hour), 128)
	if err != nil || len(rows) != 5 {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		if row.DetailsExpired || row.DetailsUntil != at.Add(3*time.Hour).UnixNano() {
			t.Fatal("new settings or stale expiry lost", row)
		}
	}
	if rows, err = s.TerminalMaintenance(ctx, 'r', at.Add(10*time.Hour), 128); err != nil || len(rows) != 0 {
		t.Fatal("disabled revisits remained scheduled", rows, err)
	}
	if err = s.ConfigureLifecycle(ctx, next); err != nil {
		t.Fatal(err)
	}
	if n, done, err = s.ReconcileLifecyclePolicy(ctx, 2); err != nil || !done || n != 0 {
		t.Fatal("unchanged policy restarted history walk", n, done, err)
	}
	for _, limit := range []int{0, 129} {
		if _, _, err = s.ReconcileLifecyclePolicy(ctx, limit); err == nil {
			t.Fatal("unbounded reconciliation accepted")
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err = s.ReconcileLifecyclePolicy(canceled, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestLifecyclePolicyChangeDoesNotRescheduleExcludedObservations(t *testing.T) {
	ctx := context.Background()
	protection, root := pageQueueFixture(t)
	s, err := OpenSpineStore(filepath.Join(root, "native"), "owner", allTestBuckets(), 4, protection)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.ConfigureLifecycle(ctx, LifecyclePolicy{}); err != nil {
		t.Fatal(err)
	}
	work := Work{URL: "http://excluded.test/", Origin: "http://excluded.test", Site: "excluded.test"}
	at := time.Unix(100, 0)
	input := lifecycleTerminalImport{Identity: "excluded", Work: work, At: at.UnixNano(), Excluded: true}
	if err = s.importLifecycleTerminals(ctx, []lifecycleTerminalImport{input}); err != nil {
		t.Fatal(err)
	}
	if err = s.ConfigureLifecycle(ctx, LifecyclePolicy{RevisitAfter: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if _, done, e := s.ReconcileLifecyclePolicy(ctx, 128); e != nil || !done {
		t.Fatal(done, e)
	}
	if due, e := s.TerminalMaintenance(ctx, 'r', at.Add(2*time.Hour), 128); e != nil || len(due) > 0 {
		t.Fatal("policy edit rescheduled excluded work", due, e)
	}
	input.Excluded = false
	if err = s.importLifecycleTerminals(ctx, []lifecycleTerminalImport{input}); err == nil {
		t.Fatal("same migration identity changed its exclusion")
	}
}
