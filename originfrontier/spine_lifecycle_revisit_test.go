package originfrontier

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func TestLifecycleRevisitPreservesPathAndWaitsForUnfinishedWork(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	s, err := OpenSpineStore(filepath.Join(root, "native"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	settings := LifecyclePolicy{RevisitAfter: time.Hour}
	if err = s.ConfigureLifecycle(ctx, settings); err != nil {
		t.Fatal(err)
	}
	work := Work{URL: "http://revisit.test/page", Origin: "http://revisit.test", Site: "revisit.test", Depth: 4, Hops: 2, Repeated: true, Source: "http://source.test/", Scope: "http://revisit.test/", RequestID: "old-request", MessageID: "old-message", QueueAttempts: 2}
	at := time.Unix(100, 0)
	now := at.Add(2 * time.Hour)
	if err = s.RecordTerminalForMaintenance(ctx, "terminal", work, at, false, settings); err != nil {
		t.Fatal(err)
	}
	due, err := s.TerminalMaintenance(ctx, 'r', now, 128)
	if err != nil || len(due) != 1 {
		t.Fatal(due, err)
	}
	pages, err := s.Append(ctx, "already-pending", []Work{work})
	if err != nil {
		t.Fatal(err)
	}
	if yes, e := s.ScheduleTerminalRevisit(ctx, due[0], now); e != nil || yes {
		t.Fatal("duplicated unfinished work", yes, e)
	}
	if err = s.Complete(ctx, pages[0].Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	if yes, e := s.ScheduleTerminalRevisit(ctx, due[0], now); e != nil || !yes {
		t.Fatal(yes, e)
	}
	if yes, e := s.ScheduleTerminalRevisit(ctx, due[0], now); e != nil || yes {
		t.Fatal("replayed revisit duplicated work", yes, e)
	}
	event, err := s.Frame(ctx, s.view.Load().Next-1)
	if err != nil || len(event.Work) != 1 {
		t.Fatal(event, err)
	}
	next := event.Work[0]
	if next.Depth != 4 || next.Hops != 2 || !next.Repeated || next.Source != work.Source || next.Scope != work.Scope || next.RequestID != "" || next.MessageID != "" || next.QueueAttempts != 0 {
		t.Fatal("revisit lost traversal or reused delivery ownership", next)
	}
	if p, c, _, _ := s.Counts(); p != 1 || c != 1 {
		t.Fatal(p, c)
	}
	if due, err = s.TerminalMaintenance(ctx, 'r', now, 128); err != nil || len(due) != 0 {
		t.Fatal("due obligation survived scheduling", due, err)
	}
}

func TestLifecycleRevisitCommitFailureRecoversSameGeneration(t *testing.T) {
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
	work := Work{URL: "http://revisit.test/", Origin: "http://revisit.test", Site: "revisit.test"}
	at := time.Unix(100, 0)
	now := at.Add(2 * time.Hour)
	if err = s.RecordTerminalForMaintenance(ctx, "terminal", work, at, false, settings); err != nil {
		t.Fatal(err)
	}
	due, err := s.TerminalMaintenance(ctx, 'r', now, 128)
	if err != nil || len(due) != 1 {
		t.Fatal(due, err)
	}
	fault := errors.New("synthetic revisit sync failure")
	s.commitBatch = func(*pebble.Batch) error { return fault }
	if yes, e := s.ScheduleTerminalRevisit(ctx, due[0], now); !errors.Is(e, fault) || yes {
		t.Fatal(yes, e)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if p, _, _, _ := s.Counts(); p != 0 {
		t.Fatal("failed commit leaked pending work", p)
	}
	if yes, e := s.ScheduleTerminalRevisit(ctx, due[0], now); e != nil || !yes {
		t.Fatal(yes, e)
	}
	if p, _, _, _ := s.Counts(); p != 1 {
		t.Fatal("recovery lost revisit", p)
	}
}
