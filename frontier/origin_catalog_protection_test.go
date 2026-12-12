package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestNativeOriginDomainBlockDoesNotScanBlockedURLPrefix(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 256; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://blocked.test/%d", n)}))
	}
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://allowed.test/", Depth: 5}))
	activateOriginFixture(t, s)
	p, err := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, err)
	defer p.Close()
	require.NoError(t, p.Update(p.Configuration().Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "blocked.test", Domain: true}}}}, p.Configuration().Rules))
	s.SetProtection(p)
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 8, 4, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
	require.Equal(t, "http://allowed.test/", page.Candidates[0].Request.URI)
	require.LessOrEqual(t, page.Inspected, 2)
	require.Zero(t, page.HostDeferred)
	require.Equal(t, 1, page.PolicyDeferred)
}

func TestNativeOriginPurgeRemovesOrderedIndexWitnesses(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 16; n++ {
		for _, host := range []string{"blocked.test", "allowed.test"} {
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://%s/%d", host, n)}))
		}
	}
	activateOriginFixture(t, s)
	match := protection.NewMatcher([]protection.Entry{{Domain: true, Value: "blocked.test"}}, nil).Matches
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.Prefix = []byte("mc/order/node/")
		iterator := tx.NewIterator(options)
		defer iterator.Close()
		for iterator.Seek(options.Prefix); iterator.ValidForPrefix(options.Prefix); iterator.Next() {
			var node catalogOrderNode
			require.NoError(t, readStored(tx, string(iterator.Item().Key()), &node))
			require.NotContains(t, string(node.Min), "blocked.test")
		}
		return nil
	}))
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 128, 32, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 16)
}

func TestNativeOriginURLBlockStillFindsOtherPagesAtOrigin(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	for _, uri := range []string{"http://mixed.test/", "http://mixed.test/allowed"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	}
	activateOriginFixture(t, s)
	p, err := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, err)
	defer p.Close()
	require.NoError(t, p.Update(p.Configuration().Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "http://mixed.test/"}}}}, p.Configuration().Rules))
	s.SetProtection(p)
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 8, 4, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
	require.Equal(t, "http://mixed.test/allowed", page.Candidates[0].Request.URI)
}

func TestNativeReservedProtectionAndPurge(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	uri := "http://reserved-protection.test/"
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	var c Candidate
	require.NoError(t, s.view(func(tx *badger.Txn) error { return s.readCandidate(tx, uri, &c) }))
	c, err = s.Reserve(ctx, c)
	require.NoError(t, err)
	// A reservation made before migration must become a live recovery reference.
	activateOriginFixture(t, s)
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 8, 8, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	s.SetProtection(policy)
	incident, err := policy.Trigger(uri, "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	page, err = s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 8, 8, nil, nil)
	require.NoError(t, err)
	require.Empty(t, page.Candidates)
	require.Positive(t, page.PolicyDeferred)
	match := protection.NewMatcher(nil, incident.Targets).Matches
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		root, e := orderRoot(tx, []byte(catalogReservedPrefix))
		require.Zero(t, root)
		return e
	}))
}

func TestNativeOriginPartialCompactionPurgesSurvivingLegacyReferences(t *testing.T) {
	for _, cleanedEarly := range []bool{false, true} {
		t.Run(fmt.Sprint("canonical_already_clean_", cleanedEarly), func(t *testing.T) {
			ctx := context.Background()
			s, err := OpenStore(StoreParams{Path: t.TempDir()})
			require.NoError(t, err)
			defer s.Close()
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://a-first.test/"}))
			const retained = "http://zz-retained.test/page"
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: retained, Origin: "http://blocked-source.test/page", ScopeRoot: "http://blocked-source.test/"}))
			activateShadowOriginFixture(t, s)
			state, err := s.CompactOriginCatalog(ctx, 1)
			require.NoError(t, err)
			require.True(t, state.Primary)
			require.False(t, state.Compacted)
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = s.CompactOriginCatalog(cancelled, 1)
			require.ErrorIs(t, err, context.Canceled)
			page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", ScanCursor{}, 128, 8, nil, nil)
			require.NoError(t, err)
			require.Len(t, page.Candidates, 2, "holding retirement must not disable native scheduling")
			if cleanedEarly {
				require.NoError(t, s.update(func(tx *badger.Txn) error {
					var c Candidate
					if err := s.readCandidate(tx, retained, &c); err != nil {
						return err
					}
					c.Request.Origin = ""
					c.Request.ScopeRoot = ""
					c.NormalPinned = true
					return s.writeCandidate(tx, c)
				}))
			}
			match := protection.NewMatcher([]protection.Entry{{Domain: true, Value: "blocked-source.test"}}, nil).Matches
			require.NoError(t, s.PurgeMatching(ctx, match))
			require.NoError(t, s.VerifyNoMatches(ctx, match))
			require.NoError(t, s.view(func(tx *badger.Txn) error {
				var c Candidate
				require.NoError(t, s.readCandidate(tx, retained, &c))
				require.Empty(t, c.Request.Origin)
				require.Empty(t, c.Request.ScopeRoot)
				var legacy Candidate
				err := readStored(tx, "u/"+retained, &legacy)
				if err == nil {
					require.Empty(t, legacy.Request.Origin)
					require.Empty(t, legacy.Request.ScopeRoot)
				} else {
					require.ErrorIs(t, err, badger.ErrKeyNotFound)
				}
				return nil
			}))
		})
	}

}
