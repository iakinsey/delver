package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func TestNativeFactsAndCompletionShareSyncInEitherArrivalOrder(t *testing.T) {
	for _, nativeFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(nativeFirst), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
			if e != nil {
				t.Fatal(e)
			}
			defer s.Close()
			pages, e := s.Append(ctx, "seed", []Work{{URL: "http://site.test/", Origin: "http://site.test", Site: "site.test"}})
			if e != nil {
				t.Fatal(e)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			held := make(chan spineResult, 1)
			go func() {
				held <- s.submit(ctx, spineRequest{apply: func(*spineView, *pebble.Batch) error { close(entered); <-release; return nil }})
			}()
			<-entered
			syncing, finish := make(chan struct{}), make(chan struct{})
			var finishOnce sync.Once
			finishSync := func() { finishOnce.Do(func() { close(finish) }) }
			defer finishSync()
			commits := 0
			s.commitBatch = func(b *pebble.Batch) error {
				commits++
				if commits == 2 {
					close(syncing)
					<-finish
				}
				return b.Commit(pebble.Sync)
			}
			completion := spineRequest{ctx: ctx, queued: time.Now(), sequence: pages[0].Sequence, slots: []int{0}, done: make(chan spineResult, 1)}
			result := make(chan error, 1)
			enqueueNative := func() {
				go func() {
					_, e := s.CommitEffects(ctx, NativeEffects{Identity: "response", Visited: []string{"http://site.test/"}})
					result <- e
				}()
			}
			waitQueued := func(n int) {
				deadline := time.Now().Add(2 * time.Second)
				for len(s.writes) != n {
					if time.Now().After(deadline) {
						t.Fatal("owner input did not arrive")
					}
					time.Sleep(time.Millisecond)
				}
			}
			if nativeFirst {
				enqueueNative()
				waitQueued(1)
				s.writes <- completion
			} else {
				s.writes <- completion
				enqueueNative()
			}
			waitQueued(2)
			unblock()
			if r := <-held; r.err != nil {
				t.Fatal(r.err)
			}
			<-syncing
			if pending, completed, _, _ := s.Counts(); pending != 1 || completed != 0 {
				t.Fatal("view published before sync", pending, completed)
			}
			select {
			case <-result:
				t.Fatal("native acknowledged before sync")
			default:
			}
			select {
			case <-completion.done:
				t.Fatal("completion acknowledged before sync")
			default:
			}
			finishSync()
			if e = <-result; e != nil {
				t.Fatal(e)
			}
			if r := <-completion.done; r.err != nil {
				t.Fatal(r.err)
			}
			if commits != 2 {
				t.Fatal("mixed waiting inputs did not share commit", commits)
			}
			if pending, completed, _, _ := s.Counts(); pending != 0 || completed != 1 {
				t.Fatal(pending, completed)
			}
			rows, e := s.ReportEffects(ctx, 0, 128)
			if e != nil || len(rows) != 1 {
				t.Fatal(rows, e)
			}
		})
	}
}
