package originfrontier

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

func TestProjectionDoesNotJoinReclamationBehindForegroundSync(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "source"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receiver, err := report.Open(filepath.Join(root, "receiver.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	sources := []SpineReportSource{{Store: s, Source: "test/source"}}
	first, err := s.CommitEffects(ctx, NativeEffects{Identity: "initial", Visited: []string{"http://fixture.test/"}, Work: []Work{{URL: "http://fixture.test/pending", Origin: "http://fixture.test", Site: "fixture.test"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ProjectReportSourcesPass(ctx, receiver, sources); err != nil {
		t.Fatal(err)
	}
	// The receiving checkpoint is durable, but its source payload still exists.
	if cursor, _ := s.ReportRetirementCursor(ctx); cursor != 0 {
		t.Fatal(cursor)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	originalCommit := s.commitBatch
	s.commitBatch = func(batch *pebble.Batch) error { close(entered); <-release; return originalCommit(batch) }
	workDone := make(chan error, 1)
	go func() {
		_, e := s.CommitEffects(ctx, NativeEffects{Identity: "foreground", Visited: []string{"http://other.test/"}})
		workDone <- e
	}()
	<-entered
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	type result struct {
		debt uint64
		err  error
	}
	passDone := make(chan result, 1)
	go func() { debt, e := projectReportSourcesPass(ctx, receiver, sources, nil); passDone <- result{debt, e} }()
	select {
	case got := <-passDone:
		if got.err != nil || got.debt == 0 {
			t.Fatal("uncompleted reclamation must remain visible", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("projection waited behind foreground Sync")
	}
	select {
	case e := <-workDone:
		t.Fatal("work acknowledged before commit", e)
	default:
	}
	pending := s.pendingRetirement.Load()
	if pending == nil || pending.completed.Load() != nil || s.retirementPendingAge() <= 0 {
		t.Fatal("missing pending reclamation")
	}
	if cursor, _ := s.ReportRetirementCursor(ctx); cursor != 0 {
		t.Fatal("reclaimed before owner turn", cursor)
	}
	close(release)
	released = true
	if err = <-workDone; err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for pending.completed.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if pending.completed.Load() == nil {
		t.Fatal("reclamation starved behind foreground writes")
	}
	timings := map[string]time.Duration{}
	if err = s.pollReportRetirement(ctx, first.Sequence, func(name string, d time.Duration) { timings[name] = d }); err != nil {
		t.Fatal(err)
	}
	if timings["frontier_retirement_wait"] <= 0 || timings["frontier_retirement_service"] <= 0 || timings["frontier_retirement_total"] < timings["frontier_retirement_wait"] {
		t.Fatal("actual reclamation timings missing", timings)
	}
	if cursor, _ := s.ReportRetirementCursor(ctx); cursor != first.Sequence {
		t.Fatal(cursor)
	}
	if count, _, _, _ := s.Counts(); count != 1 {
		t.Fatal("reclamation altered pending work", count)
	}
}

func TestAsyncRetirementFailureVisibleAndRestartRecoverable(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "source")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	effect, err := s.CommitEffects(ctx, NativeEffects{Identity: "effect", Visited: []string{"http://fixture.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("controlled reclamation failure")
	s.retireBatch = func(*pebble.Batch) error { return failure }
	if err = s.pollReportRetirement(ctx, effect.Sequence, nil); err != nil {
		t.Fatal(err)
	}
	task := s.pendingRetirement.Load()
	deadline := time.Now().Add(2 * time.Second)
	for task.completed.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if task.completed.Load() == nil {
		t.Fatal("owner did not finish")
	}
	if err = s.pollReportRetirement(ctx, effect.Sequence, nil); !errors.Is(err, failure) {
		t.Fatal("error hidden", err)
	}
	if cursor, _ := s.ReportRetirementCursor(ctx); cursor != 0 {
		t.Fatal("failed reclamation advanced cursor", cursor)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if cursor, count, err := s.RetireReportEffects(ctx, effect.Sequence); err != nil || cursor != effect.Sequence || count != 1 {
		t.Fatal(cursor, count, err)
	}
}

func TestAsyncRetirementMailboxBoundedAndCancellationRetainsInput(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "source"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	effect, err := s.CommitEffects(ctx, NativeEffects{Identity: "initial", Visited: []string{"http://fixture.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	original := s.commitBatch
	s.commitBatch = func(b *pebble.Batch) error { close(entered); <-release; return original(b) }
	workDone := make(chan error, 1)
	go func() {
		_, e := s.CommitEffects(ctx, NativeEffects{Identity: "foreground", Visited: []string{"http://other.test/"}})
		workDone <- e
	}()
	<-entered
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	cancelled, cancel := context.WithCancel(ctx)
	if err = s.pollReportRetirement(cancelled, effect.Sequence, nil); err != nil {
		t.Fatal(err)
	}
	task := s.pendingRetirement.Load()
	var callers sync.WaitGroup
	for i := 0; i < 100; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			if e := s.pollReportRetirement(ctx, effect.Sequence, nil); e != nil {
				t.Error(e)
			}
		}()
	}
	callers.Wait()
	if s.pendingRetirement.Load() != task || len(s.retirements) != 1 {
		t.Fatal("unbounded reclamation requests", len(s.retirements))
	}
	cancel()
	close(release)
	released = true
	if err = <-workDone; err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for task.completed.Load() == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if task.completed.Load() == nil {
		t.Fatal("cancelled retirement did not finish")
	}
	if err = s.pollReportRetirement(ctx, effect.Sequence, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation hidden", err)
	}
	if cursor, _ := s.ReportRetirementCursor(ctx); cursor != 0 {
		t.Fatal("cancelled reclamation removed input", cursor)
	}
	if cursor, n, e := s.RetireReportEffects(ctx, effect.Sequence); e != nil || cursor != effect.Sequence || n != 1 {
		t.Fatal(cursor, n, e)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = s.pollReportRetirement(ctx, effect.Sequence, nil); !errors.Is(err, ErrClosed) {
		t.Fatal("closed store accepted reclamation", err)
	}
}
