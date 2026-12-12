package frontier

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestWaitingEvidenceReadFollowsNewCommittedSnapshot(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	s.EnableEvidenceOwner()
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	finish := func() { releaseOnce.Do(func() { close(release) }) }
	defer finish()
	first := make(chan error, 1)
	go func() {
		first <- s.boundedReadView(func(tx *badger.Txn) error { close(entered); <-release; return nil })
	}()
	<-entered
	s.originViews.mu.Lock()
	old := s.originViews.current
	s.originViews.mu.Unlock()
	second := make(chan error, 1)
	go func() {
		second <- s.boundedReadView(func(tx *badger.Txn) error { _, err := tx.Get([]byte("synthetic/new")); return err })
	}()
	require.Eventually(t, func() bool { s.originViews.mu.Lock(); defer s.originViews.mu.Unlock(); return old.readers == 2 }, time.Second, time.Millisecond)
	require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Set([]byte("synthetic/new"), []byte("committed")) }))
	select {
	case err := <-second:
		require.NoError(t, err)
	case <-time.After(time.Second):
		finish()
		require.NoError(t, <-first)
		<-second
		t.Fatal("reader stayed behind retired transaction after a new committed view was published")
	}
	finish()
	require.NoError(t, <-first)
}

func TestClosingEvidenceOwnerWakesQueuedReaders(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	s.EnableEvidenceOwner()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	defer finish()
	first := make(chan error, 1)
	go func() {
		first <- s.boundedReadView(func(tx *badger.Txn) error { close(entered); <-release; return nil })
	}()
	<-entered
	s.originViews.mu.Lock()
	old := s.originViews.current
	s.originViews.mu.Unlock()
	second := make(chan error, 1)
	go func() {
		second <- s.boundedReadView(func(tx *badger.Txn) error { t.Error("queued callback began during close"); return nil })
	}()
	require.Eventually(t, func() bool { s.originViews.mu.Lock(); defer s.originViews.mu.Unlock(); return old.readers == 2 }, time.Second, time.Millisecond)
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-second:
		require.ErrorIs(t, err, badger.ErrDBClosed)
	case <-time.After(time.Second):
		t.Fatal("queued reader kept close pinned")
	}
	select {
	case err := <-closed:
		t.Fatal("close passed the active read", err)
	default:
	}
	finish()
	require.NoError(t, <-first)
	require.NoError(t, <-closed)
}

func TestEvidenceReadersRemainMonotonicAcrossPublication(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	s.EnableEvidenceOwner()
	require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "synthetic/count", 0) }))
	var wait sync.WaitGroup
	failures := make(chan error, 8)
	for worker := 0; worker < 8; worker++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			last := 0
			for i := 0; i < 100; i++ {
				err := s.boundedReadView(func(tx *badger.Txn) error {
					var current int
					if err := read(tx, "synthetic/count", &current); err != nil {
						return err
					}
					if current < last {
						return fmt.Errorf("snapshot went backward: %d to %d", last, current)
					}
					last = current
					return nil
				})
				if err != nil {
					failures <- err
					return
				}
			}
		}()
	}
	for i := 1; i <= 100; i++ {
		require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "synthetic/count", i) }))
	}
	wait.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
}
