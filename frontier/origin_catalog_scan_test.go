package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestNativeOriginPublicInterfacesUseActiveIndexes(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	activateOriginFixture(t, s)
	for _, uri := range []string{"http://busy.alpha.test/a", "http://ready.alpha.test/a", "http://other.test/a"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	}
	// New admissions must not require the retired, URL-sized ordering indexes.
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		it.Seek([]byte("b/"))
		require.False(t, it.ValidForPrefix([]byte("b/")))
		return nil
	}))
	ready := func(r message.FetcherRequest) (bool, error) { return r.Host != "busy.alpha.test", nil }
	page, err := s.ScanPublicationCandidates(ctx, "host_diverse", ScanCursor{}, 128, ready)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 2)
	for _, c := range page.Candidates {
		require.NotEqual(t, "busy.alpha.test", c.Request.Host)
	}
	require.Equal(t, 1, page.HostDeferred)
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		rows, err := s.Candidates(ctx, strategy, "", 128)
		require.NoError(t, err)
		if strategy == "host_diverse" || strategy == "adaptive" {
			require.Len(t, rows, 2)
		} else {
			require.Len(t, rows, 3)
		}
	}
}

func activateOriginFixture(t testing.TB, s *Store) {
	t.Helper()
	activateShadowOriginFixture(t, s)
	compactOriginFixture(t, s, 128)
}

func activateShadowOriginFixture(t testing.TB, s *Store) {
	t.Helper()
	ctx := context.Background()
	for {
		state, err := s.PrepareOriginCatalog(ctx, 128)
		require.NoError(t, err)
		if state.Phase == "ready" {
			break
		}
	}
	for {
		state, err := s.VerifyOriginCatalog(ctx, 128)
		require.NoError(t, err)
		if state.Verified {
			break
		}
	}
	require.NoError(t, s.ActivateOriginCatalog(ctx, func() error { return nil }))
}

func TestNativeOriginSelectionSkipsBusyOriginButRetainsReadySibling(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	for n := 0; n < 256; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://busy.alpha.test/%03d", n)}))
	}
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://ready.alpha.test/", Depth: 1}))
	activateOriginFixture(t, s)
	page, err := s.ScanOriginPublicationCandidates(ctx, "host_diverse", "", ScanCursor{}, 64, 24, nil, func(origin string) (int, error) {
		if origin == "http://busy.alpha.test" {
			return 0, nil
		}
		return 2, nil
	})
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
	require.Equal(t, "http://ready.alpha.test/", page.Candidates[0].Request.URI)
	require.LessOrEqual(t, page.Inspected, 4)
	require.Equal(t, 1, page.HostDeferred)
}

func TestNativeOriginReadinessExpiresAtTheRecordedClock(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), OriginDelay: Lifetime(time.Second)})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s.clock = func() time.Time { return now }
	for n := 0; n < 2; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://paced.test/%d", n)}))
	}
	activateOriginFixture(t, s)
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 64, 1, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
	_, err = s.Reserve(ctx, page.Candidates[0])
	require.NoError(t, err)
	// The reservation is recovered through the exact reserved stream; fresh
	// work at the same origin remains delayed, without scanning its URL prefix.
	page, err = s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 64, 2, nil, nil)
	require.NoError(t, err)
	for _, c := range page.Candidates {
		require.Equal(t, "reserved", c.State)
	}
	now = now.Add(time.Second)
	page, err = s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 64, 2, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 2)
}

func TestNativeOriginSelectionRotatesBeyondTheRefillWindow(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	for domain := 0; domain < 50; domain++ {
		for sibling := 0; sibling < 2; sibling++ {
			for depth := 0; depth < 3; depth++ {
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://sibling-%d.site-%03d.test/page-%d", sibling, domain, depth), Depth: depth}))
			}
		}
	}
	activateOriginFixture(t, s)
	ready := func(message.FetcherRequest) (bool, error) { return true, nil }
	capacity := func(string) (int, error) { return 2, nil }
	last := ""
	visited := map[string]bool{}
	for round := 0; round < 10; round++ {
		// Reference the original selector over the complete eligible fixture,
		// so a limited native window cannot repeatedly favor its first sites.
		legacy, err := s.scanLegacyCandidates(ctx, "host_diverse", ScanCursor{Done: [3]bool{true, true, false}}, 4096, ready)
		require.NoError(t, err)
		page, err := s.ScanOriginPublicationCandidates(ctx, "host_diverse", last, ScanCursor{}, 4096, 7, ready, capacity)
		require.NoError(t, err)
		require.Len(t, page.Candidates, 7)
		current := last
		for len(page.Candidates) > 0 {
			a := Strategy("host_diverse").Select(legacy.Candidates, current, 0, nil)
			b := Strategy("host_diverse").Select(page.Candidates, current, 0, nil)
			require.Equal(t, legacy.Candidates[a].Request.URI, page.Candidates[b].Request.URI)
			current = site.Key(page.Candidates[b].Request.URI)
			visited[current] = true
			legacy.Candidates = append(legacy.Candidates[:a], legacy.Candidates[a+1:]...)
			page.Candidates = append(page.Candidates[:b], page.Candidates[b+1:]...)
		}
		last = current
	}
	require.Len(t, visited, 50, "sites beyond the first refill window must progress")
}

func TestNativeOriginSelectionReportsFiniteEmptySweepWithSmallWindow(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	activateOriginFixture(t, s)
	cursor := ScanCursor{}
	complete := false
	for n := 0; n < 8; n++ {
		page, err := s.ScanOriginPublicationCandidates(ctx, "host_diverse", "last.test", cursor, 1, 1, nil, nil)
		require.NoError(t, err)
		require.Empty(t, page.Candidates)
		require.LessOrEqual(t, page.Inspected, 1)
		cursor = page.Cursor
		if page.Complete {
			complete = true
			break
		}
	}
	require.True(t, complete)
}

func TestNativeOriginReservedRecoverySkipsRetiredReservationHistory(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir(), MaxPending: 2000, MaxPendingPerOrigin: 2000, OriginDelay: Lifetime(time.Nanosecond)})
	require.NoError(t, err)
	defer s.Close()
	// Keep historical deleted keys physically present, as with an audit reader.
	pinned := s.db.NewTransaction(false)
	defer pinned.Discard()
	for n := 0; n < 256; n++ {
		uri := fmt.Sprintf("http://retired-%03d.test/", n)
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
		var c Candidate
		require.NoError(t, s.view(func(tx *badger.Txn) error { return s.readCandidate(tx, uri, &c) }))
		c, err = s.Reserve(ctx, c)
		require.NoError(t, err)
		require.NoError(t, s.Published(c))
	}
	activateOriginFixture(t, s)
	uri := "http://recover-current.test/"
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	var reserved Candidate
	require.NoError(t, s.view(func(tx *badger.Txn) error { return s.readCandidate(tx, uri, &reserved) }))
	reserved, err = s.Reserve(ctx, reserved)
	require.NoError(t, err)
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 8, 8, nil, nil)
	require.NoError(t, err)
	found := false
	for _, c := range page.Candidates {
		if c.Request.URI == uri && c.State == "reserved" {
			found = true
		}
	}
	require.True(t, found, "current reservation must not wait behind deleted reservation history")
	require.LessOrEqual(t, page.Inspected, 8)
}

func TestNativeOriginReservedRecoveryReopensAnEmptyStream(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	uri := "http://new-reservation.test/"
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	activateOriginFixture(t, s)
	first, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 16, 8, nil, nil)
	require.NoError(t, err)
	require.True(t, first.Cursor.Done[0])
	require.Len(t, first.Candidates, 1)
	c, err := s.Reserve(ctx, first.Candidates[0])
	require.NoError(t, err)
	// A failed queue insertion can create a reservation after selection observed
	// the recovery stream empty. It must be recovered on the next refill.
	next, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", first.Cursor, 16, 8, nil, nil)
	require.NoError(t, err)
	require.Contains(t, next.Candidates, c)
}
