package frontier

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestOriginReadViewPublishesCommittedStateWithoutWaitingForOldReaders(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	activateOriginFixture(t, s)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	go func() {
		done <- s.selectionView(func(tx *badger.Txn) error {
			close(entered)
			<-release
			var c Candidate
			err := s.readCandidate(tx, "http://new.test/", &c)
			if err == nil {
				return fmt.Errorf("old view observed a later commit")
			}
			if err != badger.ErrKeyNotFound {
				return err
			}
			return nil
		})
	}()
	<-entered
	admitted := make(chan error, 1)
	go func() { admitted <- s.Admit(context.Background(), message.FetcherRequest{URI: "http://new.test/"}) }()
	select {
	case err := <-admitted:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		unblock()
		<-done
		t.Fatal("writer waited for an old read view")
	}
	require.NoError(t, s.selectionView(func(tx *badger.Txn) error {
		var c Candidate
		if err := s.readCandidate(tx, "http://new.test/", &c); err != nil {
			return err
		}
		require.Equal(t, "pending", c.State)
		return nil
	}))
	unblock()
	require.NoError(t, <-done)
}

func TestOriginSelectionCooldownExpiryNeedsNoWriterTransaction(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: t.TempDir()})
			require.NoError(t, err)
			defer s.Close()
			clock := time.Unix(1000, 0)
			s.clock = func() time.Time { return clock }
			for _, uri := range []string{"http://cold.first.test/a", "http://cold.first.test/b", "http://ready.second.test/a"} {
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
			}
			activateOriginFixture(t, s)
			require.NoError(t, s.update(func(tx *badger.Txn) error {
				m := originCatalogModel{db: s.db}
				return m.cool(tx, "http://cold.first.test/", clock.Add(time.Second).UnixNano(), clock.UnixNano())
			}))
			page, err := s.ScanOriginPublicationCandidates(ctx, strategy, "", ScanCursor{}, 128, 3, nil, nil)
			require.NoError(t, err)
			require.Len(t, page.Candidates, 1)
			require.Positive(t, page.Cooling)
			clock = clock.Add(2 * time.Second)
			version := s.db.MaxVersion()
			// Selection must work while a writer owns the mutex. A deadline
			// transition is a read-time predicate, not another durable commit.
			s.mu.Lock()
			done := make(chan struct{}, 1)
			go func() {
				page, err = s.ScanOriginPublicationCandidates(ctx, strategy, "", ScanCursor{}, 128, 3, nil, nil)
				done <- struct{}{}
			}()
			select {
			case <-done:
				s.mu.Unlock()
			case <-time.After(5 * time.Second):
				s.mu.Unlock()
				<-done
				t.Fatal("cooldown expiry waited for the frontier writer")
			}
			require.NoError(t, err)
			want := 3
			if strategy == "host_diverse" || strategy == "adaptive" {
				want = 2
			}
			require.Len(t, page.Candidates, want)
			require.Zero(t, page.Cooling)
			require.Equal(t, version, s.db.MaxVersion(), "selection wrote to storage")
		})
	}
}

func TestOriginReadViewCloseWaitsForRetiredSnapshots(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	activateOriginFixture(t, s)
	defer s.Close()
	entered, release, readDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	go func() { readDone <- s.selectionView(func(*badger.Txn) error { close(entered); <-release; return nil }) }()
	<-entered
	// Retire the borrowed snapshot, so it is no longer the current pointer.
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://next.test/"}))
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case <-closed:
		unblock()
		<-readDone
		t.Fatal("database closed with a retired view in use")
	case <-time.After(20 * time.Millisecond):
	}
	unblock()
	require.NoError(t, <-readDone)
	require.NoError(t, <-closed)
	require.ErrorIs(t, s.selectionView(func(*badger.Txn) error { t.Fatal("closed view was used"); return nil }), badger.ErrDBClosed)
}

func TestOriginReadViewRetiresAfterLegacyRestoration(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://retirement.test/"}))
	activateOriginFixture(t, s)
	for pass := 0; pass < 100; pass++ {
		state, err := s.RestoreLegacyOriginCatalog(context.Background(), 128, func() error { return nil })
		require.NoError(t, err)
		if state.Version == 0 {
			break
		}
		require.Less(t, pass, 99)
	}
	// A native view left pinned at the last active epoch would still expose
	// catalog records and prevent their obsolete versions being reclaimed.
	require.NoError(t, s.selectionView(func(tx *badger.Txn) error {
		_, err := tx.Get([]byte(originCatalogMigrationKey))
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		return nil
	}))
}

func TestOriginEmptyMaintenanceDoesNotWaitForAWriter(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	activateOriginFixture(t, s)
	ctx := context.Background()
	for _, run := range []struct {
		name string
		fn   func() error
	}{
		{"parked", func() error { return s.DrainParked(ctx, 128) }},
		{"retry", func() error { return s.DrainRetries(ctx, 128) }},
		{"discovery", func() error { _, err := s.DrainDiscovery(ctx, 128); return err }},
		{"routing", func() error { return s.MaintainRepeatedRouting(ctx, 128) }},
	} {
		t.Run(run.name, func(t *testing.T) {
			s.mu.Lock()
			done := make(chan error, 1)
			go func() { done <- run.fn() }()
			select {
			case err := <-done:
				s.mu.Unlock()
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				s.mu.Unlock()
				<-done
				t.Fatal("empty maintenance waited for a writer")
			}
		})
	}
}
