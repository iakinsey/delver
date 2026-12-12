package originfrontier

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func TestSpineWaitingAppendsPreserveSyncFailureAndReplayBoundaries(t *testing.T) {
	for _, faultAt := range []string{"none", "before-sync", "after-sync"} {
		t.Run(faultAt, func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "owner")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			old, err := s.Append(ctx, "old", []Work{{URL: "http://old.test/", Origin: "http://old.test", Site: "old.test"}})
			if err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			blocker := make(chan error, 1)
			go func() {
				blocker <- s.submit(ctx, spineRequest{apply: func(_ *spineView, b *pebble.Batch) error {
					close(entered)
					<-release
					return b.Set([]byte("test-append-barrier"), []byte{1}, nil)
				}}).err
			}()
			<-entered
			syncing, finish := make(chan struct{}), make(chan struct{})
			var finishOnce sync.Once
			finishSync := func() { finishOnce.Do(func() { close(finish) }) }
			defer finishSync()
			var commits atomic.Int32
			fault := errors.New("controlled append group commit failure")
			s.commitBatch = func(b *pebble.Batch) error {
				if commits.Add(1) == 2 {
					close(syncing)
					<-finish
					if faultAt == "before-sync" {
						return fault
					}
				}
				if err := b.Commit(pebble.Sync); err != nil {
					return err
				}
				if commits.Load() == 2 && faultAt == "after-sync" {
					return fault
				}
				return nil
			}
			requests := [][]Work{
				{{URL: "http://append-a.test/", Origin: "http://append-a.test", Site: "append-a.test", Depth: 3, Hops: 2}},
				{{URL: "http://append-b.test/", Origin: "http://append-b.test", Site: "append-b.test", Depth: 4, Hops: 1}},
			}
			replies := make(chan error, 3)
			waitQueued := func(n int) {
				t.Helper()
				until := time.Now().Add(3 * time.Second)
				for len(s.writes) < n && time.Now().Before(until) {
					time.Sleep(time.Millisecond)
				}
				if len(s.writes) != n {
					t.Fatal("fixture did not queue expected appends", n, len(s.writes))
				}
			}
			for i, work := range requests {
				go func(i int, work []Work) { _, err := s.Append(ctx, string(rune('a'+i)), work); replies <- err }(i, work)
				waitQueued(i + 1)
			}
			go func() { replies <- s.Complete(ctx, old[0].Sequence, []int{0}) }()
			waitQueued(3)
			unblock()
			if err := <-blocker; err != nil {
				t.Fatal(err)
			}
			<-syncing
			if pending, complete, _, _ := s.Counts(); pending != 1 || complete != 0 {
				t.Fatal("uncommitted append/completion view became visible", pending, complete)
			}
			select {
			case err := <-replies:
				t.Fatal("acknowledged append before sync", err)
			default:
			}
			finishSync()
			for i := 0; i < 3; i++ {
				err := <-replies
				if faultAt == "none" && err != nil || faultAt != "none" && !errors.Is(err, fault) {
					t.Fatal("incorrect append acknowledgment", faultAt, err)
				}
			}
			if faultAt == "none" && commits.Load() != 4 {
				t.Fatal("independent append durability boundaries changed", commits.Load())
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			pending, completed, _, _ := s.Counts()
			if faultAt == "before-sync" {
				if pending != 1 || completed != 0 {
					t.Fatal("failed batch survived", pending, completed)
				}
			} else if faultAt == "after-sync" && (pending != 2 || completed != 0) || faultAt == "none" && (pending != 2 || completed != 1) {
				t.Fatal("durable append boundary was not recovered", pending, completed)
			}
			for i, work := range requests {
				if _, err = s.Append(ctx, string(rune('a'+i)), work); err != nil {
					t.Fatal(err)
				}
			}
			if err = s.Complete(ctx, old[0].Sequence, []int{0}); err != nil {
				t.Fatal(err)
			}
			if pending, complete, _, _ := s.Counts(); pending != 2 || complete != 1 {
				t.Fatal("replay lost or duplicated work", pending, complete)
			}
		})
	}
}
