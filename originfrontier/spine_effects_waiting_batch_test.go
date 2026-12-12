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

func TestConcurrentCompositeEffectsPreserveCallerAndReplayBoundaries(t *testing.T) {
	for _, mode := range []string{"disjoint", "overlap", "before-sync", "after-sync"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "owner")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer once.Do(func() { close(release) })
			var calls atomic.Int32
			fault := errors.New("controlled composite commit failure")
			s.commitBatch = func(b *pebble.Batch) error {
				call := calls.Add(1)
				if call == 1 {
					close(entered)
					<-release
				}
				if call == 2 && mode == "before-sync" {
					return fault
				}
				if err := b.Commit(pebble.Sync); err != nil {
					return err
				}
				if call == 2 && mode == "after-sync" {
					return fault
				}
				return nil
			}
			barrier := make(chan error, 1)
			go func() {
				barrier <- s.submit(ctx, spineRequest{apply: func(_ *spineView, b *pebble.Batch) error { return b.Set([]byte("test-blocker"), []byte{1}, nil) }}).err
			}()
			<-entered
			inputs := [][]NativeEffects{
				{batchEffect("a", "http://site.test/a"), batchEffect("b", "http://site.test/b")},
				{batchEffect("c", "http://site.test/c"), batchEffect("d", "http://site.test/d")},
			}
			wantKnown, wantCommits := uint64(4), int32(3)
			if mode == "before-sync" || mode == "after-sync" {
				wantCommits = 2
			}
			if mode == "overlap" {
				inputs[1][1] = inputs[0][1]
				wantKnown, wantCommits = 3, 3
			}
			answers := make(chan error, 2)
			for _, input := range inputs {
				go func(in []NativeEffects) { _, err := s.CommitEffectsBatch(ctx, in); answers <- err }(input)
			}
			deadline := time.Now().Add(3 * time.Second)
			for len(s.writes) != 2 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if len(s.writes) != 2 {
				t.Fatal("fixture did not queue both composites")
			}
			once.Do(func() { close(release) })
			if err := <-barrier; err != nil {
				t.Fatal(err)
			}
			for range inputs {
				err := <-answers
				if (mode == "disjoint" || mode == "overlap") && err != nil {
					t.Fatal(err)
				}
				if (mode == "before-sync" || mode == "after-sync") && !errors.Is(err, fault) {
					t.Fatal("acknowledged unconfirmed commit", err)
				}
			}
			if calls.Load() != wantCommits {
				t.Fatal("unexpected synchronous commit count", calls.Load(), wantCommits)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			for replay := 0; replay < 2; replay++ {
				for _, input := range inputs {
					if _, err := s.CommitEffectsBatch(ctx, input); err != nil {
						t.Fatal(err)
					}
				}
			}
			counts, err := s.readURLCounts(ctx, "")
			if err != nil || counts.Known != wantKnown {
				t.Fatal("replay lost or duplicated URL accounting", counts, err)
			}
			pending, _, _, _ := s.Counts()
			if pending != wantKnown {
				t.Fatal("replay lost or duplicated pending work", pending, wantKnown)
			}
		})
	}
}
