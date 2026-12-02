package frontier

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestStagedCleanupPreservesConcurrentReferenceChanges(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db")})
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	origin, scope := "https://first.test/source", "https://second.test/root"
	require.NoError(t, s.StageDiscovery(ctx, "delivery", []message.FetcherRequest{{URI: "https://allowed.test/page", Origin: origin, ScopeRoot: scope}}))
	entered, release := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	done := make(chan error, 1)
	go func() {
		done <- s.PurgeMatching(ctx, func(uri string) bool {
			if uri == origin {
				once.Do(func() { close(entered) })
				<-release
				return true
			}
			return false
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first scan did not reach origin")
	}
	// Another cleanup changes the same record while the first snapshot is open.
	concurrentPurge(t, unblock, func() error { return s.PurgeMatching(ctx, func(uri string) bool { return uri == scope }) })
	require.NoError(t, <-done)
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		it.Seek([]byte("staged/"))
		require.True(t, it.ValidForPrefix([]byte("staged/")))
		var r message.FetcherRequest
		if err := read(tx, string(it.Item().Key()), &r); err != nil {
			return err
		}
		require.Empty(t, r.Origin)
		require.Empty(t, r.ScopeRoot)
		require.Equal(t, "https://allowed.test/page", r.URI)
		return nil
	}))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["deferred_discoveries"])
}

func TestStagedCleanupPreservesConcurrentDeletion(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "db")})
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	uri := "https://blocked.test/page"
	require.NoError(t, s.StageDiscovery(ctx, "delivery", []message.FetcherRequest{{URI: uri}}))
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	_, err = policy.Trigger(uri, "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	s.SetProtection(policy)
	entered, release := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	done := make(chan error, 1)
	go func() {
		done <- s.PurgeMatching(ctx, func(raw string) bool {
			if raw == uri {
				once.Do(func() { close(entered) })
				<-release
				return true
			}
			return false
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first scan did not reach target")
	}
	concurrentPurge(t, unblock, func() error { return s.PurgeMatching(ctx, func(raw string) bool { return raw == uri }) })
	require.NoError(t, <-done)
	require.NoError(t, s.VerifyNoMatches(ctx, func(raw string) bool { return raw == uri }))
	require.NoError(t, s.StageDiscovery(ctx, "delivery", []message.FetcherRequest{{URI: uri}}))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["deferred_discoveries"])
}

// Exercise overlapping cleanup with either serialized scans or read-first scans.
func concurrentPurge(t *testing.T, unblock func(), run func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		require.NoError(t, err)
		unblock()
	case <-time.After(100 * time.Millisecond):
		unblock()
		require.NoError(t, <-done)
	}
}
