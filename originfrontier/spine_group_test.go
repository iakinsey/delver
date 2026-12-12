package originfrontier

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func TestRetirementSharesPendingURLSyncAndRecoversFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "committed", true: "failed"}[fail], func(t *testing.T) {
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "spine")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if s != nil {
					s.Close()
				}
			}()
			event, err := s.CommitEffects(context.Background(), NativeEffects{Identity: "old", Visited: []string{"http://site.test/"}})
			if err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			syncing, finish := make(chan struct{}), make(chan struct{})
			var finishOnce sync.Once
			finishSync := func() { finishOnce.Do(func() { close(finish) }) }
			defer finishSync()
			failure := errors.New("controlled grouped sync failure")
			commits := 0
			s.commitBatch = func(b *pebble.Batch) error {
				commits++
				close(syncing)
				<-finish
				if fail {
					return failure
				}
				return b.Commit(pebble.Sync)
			}
			normal := spineRequest{identity: "new-work", work: []Work{{URL: "http://site.test/new", Origin: "http://site.test", Site: "site.test"}}, groupable: true}
			normal.apply = func(v *spineView, b *pebble.Batch) error {
				_, err := s.prepareAppend(v, b, normal.identity, normal.work)
				close(entered)
				<-release
				return err
			}
			normalDone := make(chan spineResult, 1)
			go func() { normalDone <- s.submit(context.Background(), normal) }()
			<-entered
			retired := make(chan error, 1)
			go func() { _, _, err := s.RetireReportEffects(context.Background(), event.Sequence); retired <- err }()
			deadline := time.Now().Add(3 * time.Second)
			for len(s.retirements) != 1 && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			if len(s.retirements) != 1 {
				unblock()
				finishSync()
				t.Fatal("retirement did not queue")
			}
			unblock()
			<-syncing
			// Neither durable completion may be acknowledged before their shared sync.
			select {
			case <-retired:
				t.Fatal("early retirement acknowledgment")
			default:
			}
			select {
			case <-normalDone:
				t.Fatal("early URL acknowledgment")
			default:
			}
			if pending, _, _, _ := s.Counts(); pending != 0 {
				t.Fatal("uncommitted URL became visible")
			}
			finishSync()
			retireErr := <-retired
			normalResult := <-normalDone
			if fail {
				if !errors.Is(retireErr, failure) || !errors.Is(normalResult.err, failure) {
					t.Fatal(retireErr, normalResult.err)
				}
				if pending, _, _, _ := s.Counts(); pending != 0 {
					t.Fatal("failed grouped write published work")
				}
			} else if retireErr != nil || normalResult.err != nil {
				t.Fatal(retireErr, normalResult.err)
			}
			if commits != 1 {
				t.Fatal("retirement required a separate sync", commits)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			cursor, err := s.ReportRetirementCursor(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			pending, _, _, _ := s.Counts()
			rows, err := s.ReportEffects(context.Background(), 0, 128)
			if err != nil {
				t.Fatal(err)
			}
			if fail {
				if cursor != 0 || pending != 0 || len(rows) != 1 {
					t.Fatal("failed transaction changed durable state", cursor, pending, len(rows))
				}
				if _, err = s.Append(context.Background(), normal.identity, normal.work); err != nil {
					t.Fatal(err)
				}
				if _, _, err = s.RetireReportEffects(context.Background(), event.Sequence); err != nil {
					t.Fatal(err)
				}
			} else {
				if cursor != event.Sequence || pending != 1 || len(rows) != 0 {
					t.Fatal("grouped transaction lost state", cursor, pending, len(rows))
				}
				raw, c, err := s.db.Get([]byte("format"))
				if err != nil {
					t.Fatal(err)
				}
				format := string(raw)
				c.Close()
				if format != "resident-spine-4" {
					t.Fatal("group downgraded format", format)
				}
			}
		})
	}
}

func TestRetirementDiscardsRejectedCompanionMutations(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	event, err := s.CommitEffects(context.Background(), NativeEffects{Identity: "old", Visited: []string{"http://site.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseOwner := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseOwner()
	blocker := make(chan spineResult, 1)
	go func() {
		blocker <- s.submit(context.Background(), spineRequest{apply: func(*spineView, *pebble.Batch) error { close(entered); <-release; return nil }})
	}()
	<-entered
	retired := make(chan error, 1)
	go func() { _, _, err := s.RetireReportEffects(context.Background(), event.Sequence); retired <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for len(s.retirements) != 1 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if len(s.retirements) != 1 {
		t.Fatal("retirement did not queue")
	}
	failure := errors.New("controlled preparation rejection")
	companion := spineRequest{ctx: context.Background(), queued: time.Now(), groupable: true, done: make(chan spineResult, 1), apply: func(v *spineView, b *pebble.Batch) error {
		if err := b.Set([]byte("must-not-persist"), []byte("synthetic"), nil); err != nil {
			return err
		}
		v.Pending = 999
		return failure
	}}
	s.writes <- companion
	releaseOwner()
	if result := <-blocker; result.err != nil {
		t.Fatal(result.err)
	}
	if result := <-companion.done; !errors.Is(result.err, failure) {
		t.Fatal(result.err)
	}
	if err := <-retired; err != nil {
		t.Fatal(err)
	}
	if pending, _, _, _ := s.Counts(); pending != 0 {
		t.Fatal("rejected view leaked", pending)
	}
	_, closer, err := s.db.Get([]byte("must-not-persist"))
	if closer != nil {
		closer.Close()
	}
	if !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal("rejected companion writes persisted", err)
	}
	cursor, err := s.ReportRetirementCursor(context.Background())
	if err != nil || cursor != event.Sequence {
		t.Fatal("valid retirement rejected with companion", cursor, err)
	}
}

func TestRetirementPairsWithNormalMutationAlreadyPreparing(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	event, err := s.CommitEffects(context.Background(), NativeEffects{Identity: "old", Visited: []string{"http://site.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	releaseOwner := func() { once.Do(func() { close(release) }) }
	defer releaseOwner()
	before := s.writesCount.Load()
	normal := make(chan spineResult, 1)
	go func() {
		normal <- s.submit(context.Background(), spineRequest{groupable: true, apply: func(_ *spineView, b *pebble.Batch) error {
			close(entered)
			<-release
			return b.Set([]byte("synthetic-normal-record"), []byte("metadata"), nil)
		}})
	}()
	<-entered
	retired := make(chan error, 1)
	go func() { _, _, err := s.RetireReportEffects(context.Background(), event.Sequence); retired <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for len(s.retirements) != 1 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if len(s.retirements) != 1 {
		t.Fatal("retirement did not queue")
	}
	releaseOwner()
	if result := <-normal; result.err != nil {
		t.Fatal(result.err)
	}
	if err := <-retired; err != nil {
		t.Fatal(err)
	}
	if s.writesCount.Load() != before+1 || s.retirementGroups.Load() != 1 {
		t.Fatal("missed reverse-arrival pairing", s.WriteMetrics())
	}
	raw, c, err := s.db.Get([]byte("synthetic-normal-record"))
	if err != nil {
		t.Fatal(err)
	}
	value := string(raw)
	c.Close()
	if value != "metadata" {
		t.Fatal("normal mutation lost", value)
	}
}
