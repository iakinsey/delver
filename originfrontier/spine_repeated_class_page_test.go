package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

func TestPendingClassProjectionIsBoundedAndPreservesCompletionAndReplay(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "owner")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	var original [][]Work
	var sequences []uint64
	for batch, size := range []int{128, 2} {
		work := make([]Work, size)
		for i := range work {
			work[i] = Work{URL: fmt.Sprintf("https://destination.test/%d/%d", batch, i), Origin: "https://destination.test", Site: "destination.test", Source: "https://source.test/page", Depth: i, Hops: 2, Repeated: i != 1}
		}
		pages, err := s.Append(ctx, fmt.Sprint(batch), work)
		if err != nil || len(pages) != 1 {
			t.Fatal(err)
		}
		sequences = append(sequences, pages[0].Sequence)
		original = append(original, work)
	}
	completedDuringPreparation := false
	choose := func(w Work) (bool, bool, error) {
		if !completedDuringPreparation {
			completedDuringPreparation = true
			if err := s.Complete(ctx, sequences[0], []int{0}); err != nil {
				return false, false, err
			}
		}
		return false, w.Repeated || w.RepeatedExempt, nil
	}
	first, err := s.ReclassifyPendingPage(ctx, 0, choose)
	if err != nil || first.Done || first.Scanned != 128 || first.Changed != 127 || first.Cursor != sequences[0] {
		t.Fatal(first, err)
	}
	frame, err := s.Frame(ctx, sequences[0])
	if err != nil || !pageSlotDone(frame.Completed, 0) {
		t.Fatal("concurrent completion was lost", err)
	}
	for i, w := range frame.Work {
		w.Repeated, w.RepeatedExempt = original[0][i].Repeated, false
		if !reflect.DeepEqual(w, original[0][i]) {
			t.Fatal("projection changed request metadata or identity", i)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal("new class format did not reopen", err)
	}
	before := s.syncCommits.Load()
	replay, err := s.ReclassifyPendingPage(ctx, 0, choose)
	if err != nil || replay.Changed != 0 || replay.Cursor != first.Cursor || s.syncCommits.Load() != before {
		t.Fatal("replay rewrote already projected work", replay, err)
	}
	second, err := s.ReclassifyPendingPage(ctx, replay.Cursor, choose)
	if err != nil || second.Scanned != 2 || second.Changed != 1 || second.Done {
		t.Fatal(second, err)
	}
	end, err := s.ReclassifyPendingPage(ctx, second.Cursor, choose)
	if err != nil || !end.Done || end.Scanned != 0 {
		t.Fatal(end, err)
	}
	pending, completed, _, _ := s.Counts()
	if pending != 129 || completed != 1 {
		t.Fatal("projection changed lifecycle counts", pending, completed)
	}
	if _, err := policy.Trigger("https://source.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	before = s.syncCommits.Load()
	result, err := s.ReclassifyPendingPage(ctx, 0, func(w Work) (bool, bool, error) { return w.Repeated || w.RepeatedExempt, false, nil })
	if !errors.Is(err, protection.ErrBlocked) || result.Cursor != 0 || s.syncCommits.Load() != before {
		t.Fatal("class projection bypassed protection", result, err)
	}
}

func TestPendingClassProjectionCommitFailurePreservesSeekAndWork(t *testing.T) {
	for _, afterSync := range []bool{false, true} {
		t.Run(fmt.Sprint(afterSync), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "owner")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			work := []Work{{URL: "https://destination.test/", Origin: "https://destination.test", Site: "destination.test", Source: "https://source.test/", Depth: 2, Hops: 1, Repeated: true}}
			pages, err := s.Append(ctx, "pending", work)
			if err != nil {
				t.Fatal(err)
			}
			fault := errors.New("controlled class-projection sync fault")
			s.commitBatch = func(b *pebble.Batch) error {
				if afterSync {
					if err := b.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return fault
			}
			choose := func(w Work) (bool, bool, error) { return false, w.Repeated || w.RepeatedExempt, nil }
			progress, err := s.ReclassifyPendingPage(ctx, 0, choose)
			if !errors.Is(err, fault) || progress.Cursor != 0 || progress.Changed != 0 {
				t.Fatal("failed commit advanced operation progress", progress, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			progress, err = s.ReclassifyPendingPage(ctx, 0, choose)
			if err != nil || progress.Cursor != pages[0].Sequence || progress.Changed != map[bool]int{false: 1, true: 0}[afterSync] {
				t.Fatal("interrupted class projection was not replayable", progress, err)
			}
			frame, err := s.Frame(ctx, pages[0].Sequence)
			if err != nil || frame.Work[0].Repeated || !frame.Work[0].RepeatedExempt || frame.Work[0].URL != work[0].URL || frame.Work[0].Depth != 2 {
				t.Fatal("class replay changed pending request", frame, err)
			}
			pending, completed, _, _ := s.Counts()
			if pending != 1 || completed != 0 {
				t.Fatal("class replay lost lifecycle state", pending, completed)
			}
		})
	}
}
