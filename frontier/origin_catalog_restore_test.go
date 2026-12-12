package frontier

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func primaryState(t *testing.T, s *Store) map[string]Candidate {
	t.Helper()
	out := map[string]Candidate{}
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		prefix, err := primaryPrefix(tx)
		if err != nil {
			return err
		}
		for it.Seek([]byte(prefix)); it.ValidForPrefix([]byte(prefix)); it.Next() {
			var c Candidate
			if err := read(tx, string(it.Item().Key()), &c); err != nil {
				return err
			}
			out[c.Request.URI] = c
		}
		return nil
	}))
	return out
}

func TestOriginCatalogWideRecordsSplitWithoutLosingState(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 80; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://wide.test/%s/%04d", strings.Repeat("x", 32<<10), n)}))
	}
	expected := primaryState(t, s)
	activateOriginFixture(t, s)
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		return write(tx, "trap/blocked/wide.test", TrapDecision{Site: "wide.test"})
	}))
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 256, 24, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Trapped, 80)
	require.NoError(t, s.ParkOriginTraps(ctx, page.Trapped))
	for key, c := range expected {
		c.State = "trap_parked"
		expected[key] = c
	}
	for pass := 0; pass < 1000; pass++ {
		state, err := s.RestoreLegacyOriginCatalog(ctx, 128, func() error { return nil })
		require.NoError(t, err)
		if state.Version == 0 {
			break
		}
		require.Less(t, pass, 999)
	}
	require.Equal(t, expected, primaryState(t, s))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 80, counts["trap_parked"])
}

func TestOriginCatalogRestoreProjectsCurrentWorkAndResumes(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: filepath.Join(t.TempDir(), "frontier")}
	s, err := OpenStore(params)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	for n := 0; n < 20; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%02d.test/page", n), Depth: 3}))
	}
	activateOriginFixture(t, s)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://new-after-activation.test/", Depth: 1}))
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://site-19.test/page", Depth: 0}))
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 128, 2, nil, nil)
	require.NoError(t, err)
	require.NotEmpty(t, page.Candidates)
	c, err := s.Reserve(ctx, page.Candidates[0])
	require.NoError(t, err)
	require.NoError(t, s.Published(c))
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, HTTPCode: 200, Success: true}))
	require.NoError(t, s.StageDiscovery(ctx, "durable-staging-after-activation", []message.FetcherRequest{{URI: "http://staged.test/one"}, {URI: "http://staged.test/two"}}))
	family := compactTrapFixture()
	require.NoError(t, s.update(func(tx *badger.Txn) error { return s.writeTrapFamily(tx, "trap/family/"+family.ID, family) }))
	invariants := realMigrationInvariants(t, s)
	expected := primaryState(t, s)
	counts, err := s.Counts()
	require.NoError(t, err)
	_, err = s.RestoreLegacyOriginCatalog(ctx, 3, nil)
	require.Error(t, err)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.RestoreLegacyOriginCatalog(cancelled, 3, func() error { return nil })
	require.ErrorIs(t, err, context.Canceled)
	complete := false
	for pass := 0; pass < 1000; pass++ {
		state, err := s.RestoreLegacyOriginCatalog(ctx, 3, func() error { return nil })
		require.NoError(t, err)
		if pass == 5 {
			require.NoError(t, s.Close())
			s, err = OpenStore(params)
			require.NoError(t, err)
		}
		if state.Version == 0 {
			complete = true
			break
		}
	}
	require.True(t, complete, "bounded reverse projection did not finish")
	require.Equal(t, expected, primaryState(t, s))
	after, err := s.Counts()
	require.NoError(t, err)
	require.Equal(t, counts, after)
	require.Equal(t, invariants, realMigrationInvariants(t, s))
	census, err := s.ReplayPrimaryCandidates(ctx, io.Discard, nil)
	require.NoError(t, err)
	require.Zero(t, census.MissingIndexes)
	require.Zero(t, census.WrongReferences)
	require.Zero(t, census.MissingPending)
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		it.Seek([]byte("mc/"))
		require.False(t, it.ValidForPrefix([]byte("mc/")))
		item, err := tx.Get([]byte("trap/family/" + family.ID))
		if err != nil {
			return err
		}
		return item.Value(func(raw []byte) error {
			require.False(t, compactTrapEncoding(raw))
			decoded, err := decodeFamily(raw)
			require.NoError(t, err)
			require.NotEmpty(t, decoded)
			var got TrapFamily
			require.NoError(t, read(tx, "trap/family/"+family.ID, &got))
			require.Equal(t, family, got)
			return nil
		})
	}))
	require.NoError(t, s.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	require.False(t, s.originCatalogEnabled.Load())
	require.False(t, s.originCatalogSelected.Load())
	rows, err := s.Candidates(ctx, "breadth_first", "", 128)
	require.NoError(t, err)
	require.Len(t, rows, len(expected)-1)
}

func TestOriginCatalogRestoreKeepsConcurrentProjectionUpdates(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 4; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://z-%d.test/", n)}))
	}
	activateOriginFixture(t, s)
	inserted, complete := false, false
	for pass := 0; pass < 1000; pass++ {
		state, err := s.RestoreLegacyOriginCatalog(ctx, 1, func() error { return nil })
		require.NoError(t, err)
		if state.RestorePhase == "projecting" && state.RestoreCursor != "" && !inserted {
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://aaa-before-cursor.test/"}))
			inserted = true
		}
		if state.Version == 0 {
			complete = true
			break
		}
	}
	require.True(t, inserted)
	require.True(t, complete)
	rows, err := s.Candidates(ctx, "breadth_first", "", 128)
	require.NoError(t, err)
	require.Len(t, rows, 5)
	census, err := s.ReplayPrimaryCandidates(ctx, io.Discard, nil)
	require.NoError(t, err)
	require.Zero(t, census.MissingIndexes)
}

func TestOriginCatalogRestoreCancelledPreparation(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 8; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://unfinished-%d.test/", n)}))
	}
	_, err = s.PrepareOriginCatalog(ctx, 1)
	require.NoError(t, err)
	expected := primaryState(t, s)
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, err := s.RestoreLegacyOriginCatalog(ctx, 2, func() error { return nil })
		require.NoError(t, err)
		if state.Version == 0 {
			break
		}
		require.True(t, time.Now().Before(deadline))
	}
	require.Equal(t, expected, primaryState(t, s))
	rows, err := s.Candidates(ctx, "breadth_first", "", 128)
	require.NoError(t, err)
	require.Len(t, rows, 8)
}
