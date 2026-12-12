package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func TestSpineCompletionBatchCommitsBitmapsAndAcknowledgmentsTogether(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "spine")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			var work []Work
			for n := 0; n < 128; n++ {
				work = append(work, Work{URL: fmt.Sprintf("http://site.test/%d", n), Origin: "http://site.test", Site: "site.test"})
			}
			pages, err := s.Append(context.Background(), "source", work)
			if err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			held := make(chan spineResult, 1)
			go func() {
				held <- s.submit(context.Background(), spineRequest{apply: func(*spineView, *pebble.Batch) error { close(entered); <-release; return nil }})
			}()
			<-entered
			syncing, finish := make(chan struct{}), make(chan struct{})
			var finishOnce sync.Once
			finishSync := func() { finishOnce.Do(func() { close(finish) }) }
			defer finishSync()
			failure := errors.New("controlled completion batch failure")
			commits := 0
			s.commitBatch = func(b *pebble.Batch) error {
				commits++
				if commits == 2 {
					close(syncing)
					<-finish
					if fail {
						return failure
					}
				}
				return b.Commit(pebble.Sync)
			}
			var requests []spineRequest
			for n := 0; n < 128; n++ {
				r := spineRequest{ctx: context.Background(), queued: time.Now(), sequence: pages[0].Sequence, slots: []int{n}, done: make(chan spineResult, 1)}
				requests = append(requests, r)
				s.writes <- r
			}
			unblock()
			if result := <-held; result.err != nil {
				t.Fatal(result.err)
			}
			<-syncing
			if pending, done, _, _ := s.Counts(); pending != 128 || done != 0 {
				t.Fatal("partial bitmap published", pending, done)
			}
			for _, r := range requests {
				select {
				case <-r.done:
					t.Fatal("completion acknowledged before sync")
				default:
				}
			}
			finishSync()
			for _, r := range requests {
				result := <-r.done
				if fail {
					if !errors.Is(result.err, failure) {
						t.Fatal(result.err)
					}
				} else if result.err != nil {
					t.Fatal(result.err)
				}
			}
			if commits != 2 {
				t.Fatal("completion batch was split into unnecessary syncs", commits)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			pending, completed, _, _ := s.Counts()
			if fail {
				if pending != 128 || completed != 0 {
					t.Fatal("failed sync changed durable bitmaps", pending, completed)
				}
			} else {
				if pending != 0 || completed != 128 {
					t.Fatal("completion batch lost work", pending, completed)
				}
				if _, err = s.Append(context.Background(), "source", work); err != nil {
					t.Fatal(err)
				}
				if pending, _, _, _ := s.Counts(); pending != 0 {
					t.Fatal("completed replay resurrected batch")
				}
			}
		})
	}
}

func TestSpineCompletionBatchRejectsPartialNeighborWithoutLosingOtherWork(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var work []Work
	for n := 0; n < 3; n++ {
		work = append(work, Work{URL: fmt.Sprintf("http://site.test/%d", n), Origin: "http://site.test", Site: "site.test"})
	}
	pages, err := s.Append(context.Background(), "source", work)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	blocker := make(chan spineResult, 1)
	go func() {
		blocker <- s.submit(context.Background(), spineRequest{apply: func(*spineView, *pebble.Batch) error { close(entered); <-release; return nil }})
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	requests := []spineRequest{
		{ctx: context.Background(), slots: []int{0}},
		{ctx: context.Background(), slots: []int{1, -1}},
		{ctx: ctx, slots: []int{1}},
		{ctx: context.Background(), slots: []int{2}},
	}
	for n := range requests {
		requests[n].sequence = pages[0].Sequence
		requests[n].queued = time.Now()
		requests[n].done = make(chan spineResult, 1)
		s.writes <- requests[n]
	}
	unblock()
	if result := <-blocker; result.err != nil {
		t.Fatal(result.err)
	}
	for n, r := range requests {
		result := <-r.done
		switch n {
		case 1:
			if result.err == nil {
				t.Fatal("invalid neighbor accepted")
			}
		case 2:
			if !errors.Is(result.err, context.Canceled) {
				t.Fatal(result.err)
			}
		default:
			if result.err != nil {
				t.Fatal(result.err)
			}
		}
	}
	pending, completed, _, _ := s.Counts()
	if pending != 1 || completed != 2 {
		t.Fatal("rejected neighbor changed counters", pending, completed)
	}
	frame, err := s.Frame(context.Background(), pages[0].Sequence)
	if err != nil {
		t.Fatal(err)
	}
	if !pageSlotDone(frame.Completed, 0) || pageSlotDone(frame.Completed, 1) || !pageSlotDone(frame.Completed, 2) {
		t.Fatal("partial neighbor leaked into bitmap", frame.Completed)
	}
}
