package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

func TestSpineCommittedHeadsReplayAndStayReadableDuringSync(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	open := func() *SpineStore {
		s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	defer func() { s.Close() }()
	makeWork := func(depth int) []Work {
		var work []Work
		for i := 0; i < 128; i++ {
			work = append(work, Work{URL: fmt.Sprintf("http://site.test/%d/%d", depth, i), Origin: "http://site.test", Site: "site.test", Depth: depth})
		}
		return work
	}
	low, err := s.AppendUniform(context.Background(), "low", makeWork(1))
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	s.commitBatch = func(batch *pebble.Batch) error { close(entered); <-release; return batch.Commit(pebble.Sync) }
	result := make(chan error, 1)
	go func() { _, err := s.AppendUniform(context.Background(), "high", makeWork(9)); result <- err }()
	<-entered
	head, found := s.Head("http://site.test", DepthFirst)
	if !found || head.Sequence != low.Sequence {
		close(release)
		t.Fatal("uncommitted head published", head, found)
	}
	reads := make(chan error, 1)
	go func() { _, err := s.Frame(context.Background(), low.Sequence); reads <- err }()
	select {
	case err := <-reads:
		if err != nil {
			close(release)
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("committed reader waited for writer sync")
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	s.commitBatch = func(batch *pebble.Batch) error { return batch.Commit(pebble.Sync) }
	head, found = s.Head("http://site.test", DepthFirst)
	if !found || head.Depth != 9 {
		t.Fatal(head, found)
	}
	if err = s.Complete(context.Background(), low.Sequence, []int{0, 1}); err != nil {
		t.Fatal(err)
	}
	if err = s.VerifyCounters(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	pending, completed, pages, origins := s.Counts()
	if pending != 254 || completed != 2 || pages != 2 || origins != 1 {
		t.Fatal(pending, completed, pages, origins)
	}
	beforeReplay := s.writesCount.Load()
	replay, err := s.AppendUniform(context.Background(), "low", makeWork(1))
	if err != nil || replay.Sequence != low.Sequence {
		t.Fatal(replay, err)
	}
	if s.writesCount.Load() != beforeReplay {
		t.Fatal("durable append replay required another sync")
	}
	frame, err := s.Frame(context.Background(), low.Sequence)
	if err != nil || !pageSlotDone(frame.Completed, 0) || len(frame.Work) != 128 {
		t.Fatal(frame.Sequence, err)
	}
	if _, err = OpenSpineStore(path, "wrong", allTestBuckets(), 4, policy); err == nil {
		t.Fatal("duplicate owner opened live store")
	}
}
func TestSpineFailedCommitPublishesNothing(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	failure := errors.New("injected durable commit failure")
	s.commitBatch = func(*pebble.Batch) error { return failure }
	_, err = s.AppendUniform(context.Background(), "failed", []Work{{URL: "http://site.test/", Origin: "http://site.test", Site: "site.test"}})
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, found := s.Head("http://site.test", BreadthFirst); found {
		t.Fatal("failed durable state exposed")
	}
	pending, _, pages, _ := s.Counts()
	if pending != 0 || pages != 0 {
		t.Fatal(pending, pages)
	}
}

func TestSpineMixedAppendCommitsAllOriginPagesTogether(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var work []Work
	for i := 0; i < 128; i++ {
		host := fmt.Sprintf("site%d.test", i%4)
		work = append(work, Work{ID: uint64(i + 1), URL: fmt.Sprintf("http://%s/%d", host, i), Origin: "http://" + host, Site: host, Depth: i % 3})
	}
	commits := 0
	s.commitBatch = func(batch *pebble.Batch) error { commits++; return batch.Commit(pebble.Sync) }
	pages, err := s.Append(context.Background(), "mixed", work)
	if err != nil || len(pages) != 1 || commits != 1 {
		t.Fatal(len(pages), commits, err)
	}
	visited := map[uint64]bool{}
	for _, page := range pages {
		frame, err := s.Frame(context.Background(), page.Sequence)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range frame.Work {
			if visited[w.ID] {
				t.Fatal("duplicate split input", w.ID)
			}
			visited[w.ID] = true
			if len(page.Refs) != 12 {
				t.Fatal("missing compact origin references")
			}
		}
	}
	if len(visited) != 128 {
		t.Fatal("lost split input", len(visited))
	}
	first := pages[0]
	var slots []int
	for i := 0; i < 8; i++ {
		slots = append(slots, i)
	}
	if err = s.Complete(context.Background(), first.Sequence, slots); err != nil {
		t.Fatal(err)
	}
	replay, err := s.Append(context.Background(), "mixed", work)
	if err != nil || len(replay) != 1 {
		t.Fatal("partial completion broke replay", len(replay), err)
	}
	pending, completed, _, _ := s.Counts()
	if pending+completed != 128 || completed != 8 {
		t.Fatal(pending, completed)
	}
}

func TestSpineProtectionRejectsBeforeDurableWrite(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	blocked := "http://blocked.test/"
	if _, err = policy.Trigger(blocked, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	commits := 0
	s.commitBatch = func(batch *pebble.Batch) error { commits++; return batch.Commit(pebble.Sync) }
	_, err = s.Append(context.Background(), "blocked", []Work{{URL: blocked, Origin: "http://blocked.test", Site: "blocked.test"}})
	if !errors.Is(err, protection.ErrBlocked) || commits != 0 {
		t.Fatal("blocked data reached durable writer", commits, err)
	}
	pages, err := s.Append(context.Background(), "allowed", []Work{{URL: "http://allowed.test/", Origin: "http://allowed.test", Site: "allowed.test", Source: blocked, Scope: blocked}})
	if err != nil || len(pages) != 1 {
		t.Fatal(pages, err)
	}
	frame, err := s.Frame(context.Background(), pages[0].Sequence)
	if err != nil || frame.Work[0].Source != "" || frame.Work[0].Scope != "" {
		t.Fatal("blocked provenance persisted", err)
	}
}

func TestSpineCloseWaitsForRetiredCommittedReader(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Append(context.Background(), "later", []Work{{URL: "http://site.test/", Origin: "http://site.test", Site: "site.test"}})
	if err != nil {
		lease.reader.release()
		s.Close()
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		lease.reader.release()
		t.Fatal("storage closed over a live retired reader", err)
	case <-time.After(20 * time.Millisecond):
	}
	lease.reader.release()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("retired reader prevented shutdown after release")
	}
}

func TestSpineCompletedAppendReplayKeepsColdReceipt(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	work := []Work{{URL: "http://site.test/", Origin: "http://site.test", Site: "site.test"}}
	pages, err := s.Append(context.Background(), "completed-delivery", work)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(context.Background(), pages[0].Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	before := s.writesCount.Load()
	replay, err := s.Append(context.Background(), "completed-delivery", work)
	if err != nil || len(replay) != 1 || replay[0].Sequence != pages[0].Sequence {
		t.Fatal(replay, err)
	}
	if s.writesCount.Load() != before {
		t.Fatal("completed replay issued a new sync")
	}
	pending, completed, active, _ := s.Counts()
	if pending != 0 || completed != 1 || active != 0 {
		t.Fatal("completed replay resurrected URL work", pending, completed, active)
	}
}
