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
	"github.com/iakinsey/delver/report"
)

func TestNativeWaitingInputsShareSyncWithoutEarlyAcknowledgment(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "spine")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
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
			failure := errors.New("controlled native group sync failure")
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
			results := make(chan error, 8)
			for i := 0; i < 8; i++ {
				go func(i int) {
					_, e := s.CommitEffects(context.Background(), NativeEffects{Identity: fmt.Sprintf("analysis-%d", i), Work: []Work{{URL: fmt.Sprintf("http://target.test/%d", i), Origin: "http://target.test", Site: "target.test"}}, Edges: []report.URL{{URI: fmt.Sprintf("http://target.test/%d", i), Origin: "http://source.test/"}}})
					results <- e
				}(i)
			}
			deadline := time.Now().Add(2 * time.Second)
			for len(s.writes) != 8 {
				if time.Now().After(deadline) {
					t.Fatal("input did not reach owner")
				}
				time.Sleep(time.Millisecond)
			}
			unblock()
			if r := <-held; r.err != nil {
				t.Fatal(r.err)
			}
			<-syncing
			if pending, _, _, _ := s.Counts(); pending != 0 {
				t.Fatal("uncommitted view published", pending)
			}
			select {
			case <-results:
				t.Fatal("input acknowledged before sync")
			default:
			}
			finishSync()
			for i := 0; i < 8; i++ {
				e := <-results
				if fail && !errors.Is(e, failure) || !fail && e != nil {
					t.Fatal(e)
				}
			}
			if commits != 2 {
				t.Fatal("already waiting inputs did not share a sync", commits)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			expected := uint64(8)
			if fail {
				expected = 0
			}
			if pending, _, _, _ := s.Counts(); pending != expected {
				t.Fatal("restart lost atomic state", pending, expected)
			}
			events, e := s.ReportEffects(context.Background(), 0, 128)
			if e != nil || uint64(len(events)) != expected {
				t.Fatal(len(events), expected, e)
			}
			if !fail {
				for i := 0; i < 8; i++ {
					if _, e = s.CommitEffects(context.Background(), NativeEffects{Identity: fmt.Sprintf("analysis-%d", i), Work: []Work{{URL: fmt.Sprintf("http://target.test/%d", i), Origin: "http://target.test", Site: "target.test"}}, Edges: []report.URL{{URI: fmt.Sprintf("http://target.test/%d", i), Origin: "http://source.test/"}}}); e != nil {
						t.Fatal(e)
					}
				}
				if pending, _, _, _ := s.Counts(); pending != 8 {
					t.Fatal("replay duplicated work", pending)
				}
			}
		})
	}
}
