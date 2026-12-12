package frontier

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func compactOriginFixture(t testing.TB, s *Store, limit int) {
	t.Helper()
	for pass := 0; pass < 10000; pass++ {
		state, err := s.CompactOriginCatalog(context.Background(), limit)
		require.NoError(t, err)
		if state.Compacted {
			return
		}
	}
	t.Fatal("canonical candidate compaction did not finish")
}

func TestOriginCatalogCanonicalRestoreWaitsForLateProtectionCleanup(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	for _, uri := range []string{"http://blocked.test/", "http://unrelated.test/"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	}
	activateOriginFixture(t, s)
	policy, err := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, err)
	defer policy.Close()
	require.NoError(t, policy.Update(policy.Configuration().Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "blocked.test", Domain: true}}}}, policy.Configuration().Rules))
	s.SetProtection(policy)
	_, err = s.RestoreLegacyOriginCatalog(ctx, 128, func() error { return nil })
	require.Error(t, err)
	require.Contains(t, err.Error(), "protection cleanup")
	state, err := s.OriginCatalogStatus(ctx)
	require.NoError(t, err)
	require.True(t, state.Primary)
	match := func(uri string) bool { return strings.HasPrefix(uri, "http://blocked.test/") }
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	for pass := 0; pass < 100; pass++ {
		state, err = s.RestoreLegacyOriginCatalog(ctx, 128, func() error { return nil })
		require.NoError(t, err)
		if state.Version == 0 {
			break
		}
		require.Less(t, pass, 99)
	}
	require.Len(t, primaryState(t, s), 1)
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["pending_and_active"])
}

func TestOriginCatalogCanonicalPayloadSurvivesRestartAndRollback(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		t.Run(strategy, func(t *testing.T) {
			ctx := context.Background()
			params := StoreParams{Path: t.TempDir()}
			s, err := OpenStore(params)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()
			for n := 0; n < 20; n++ {
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%02d.test/page", n), Depth: 3}))
			}
			activateShadowOriginFixture(t, s)
			state, err := s.CompactOriginCatalog(ctx, 1)
			require.NoError(t, err)
			require.True(t, state.Primary)
			require.False(t, state.Compacted)
			// Both a mutation of an unretired legacy row and an insertion
			// behind its cursor must use only the numeric-ID payload.
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://site-19.test/page", Depth: 0}))
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://aaa.test/new"}))
			require.NoError(t, s.Close())
			s, err = OpenStore(params)
			require.NoError(t, err)
			compactOriginFixture(t, s, 3)
			require.NoError(t, s.view(func(tx *badger.Txn) error {
				it := tx.NewIterator(badger.DefaultIteratorOptions)
				defer it.Close()
				it.Seek([]byte("u/"))
				require.False(t, it.ValidForPrefix([]byte("u/")), "redundant payloads remain")
				var c Candidate
				require.NoError(t, s.readCandidate(tx, "http://site-19.test/page", &c))
				require.Zero(t, c.Request.Depth)
				return nil
			}))
			rows, err := s.Candidates(ctx, strategy, "", 128)
			require.NoError(t, err)
			require.NotEmpty(t, rows)
			reserved, err := s.Reserve(ctx, rows[0])
			require.NoError(t, err)
			require.NoError(t, s.Published(reserved))
			require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: reserved.Request, Success: true, HTTPCode: 200}))
			expected := primaryState(t, s)
			before, err := s.Counts()
			require.NoError(t, err)
			for pass := 0; pass < 1000; pass++ {
				state, err = s.RestoreLegacyOriginCatalog(ctx, 3, func() error { return nil })
				require.NoError(t, err)
				if state.Version == 0 {
					break
				}
				require.Less(t, pass, 999)
			}
			require.Equal(t, expected, primaryState(t, s))
			after, err := s.Counts()
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestOriginCatalogCanonicalReportAndPurgeDuringCompaction(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 12; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://site-%02d.test/", n)}))
	}
	activateShadowOriginFixture(t, s)
	_, err = s.CompactOriginCatalog(ctx, 1)
	require.NoError(t, err)
	// Complete a still-present legacy row before purging. Cleanup must use
	// its current canonical state rather than decrementing stale pending data.
	var current Candidate
	require.NoError(t, s.view(func(tx *badger.Txn) error { return s.readCandidate(tx, "http://site-11.test/", &current) }))
	current, err = s.Reserve(ctx, current)
	require.NoError(t, err)
	require.NoError(t, s.Published(current))
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: current.Request, Success: true, HTTPCode: 200}))
	match := func(uri string) bool { return strings.HasPrefix(uri, "http://site-11.test/") }
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	compactOriginFixture(t, s, 2)
	census, err := s.ReplayPrimaryCandidates(ctx, io.Discard, nil)
	require.NoError(t, err)
	require.EqualValues(t, 11, census.Records)
	require.Zero(t, census.MissingIndexes)
	require.Zero(t, census.WrongReferences)
	seen := map[string]bool{}
	cursor := ""
	for pass := 0; pass < 20; pass++ {
		rows, next, err := s.ReportPage(ctx, cursor, 2)
		require.NoError(t, err)
		for _, row := range rows {
			require.False(t, seen[row.URI])
			seen[row.URI] = true
		}
		if next == "" {
			break
		}
		require.True(t, strings.HasPrefix(next, "origin:"))
		cursor = next
	}
	require.Len(t, seen, 11)
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 11, counts["pending_and_active"])
}
