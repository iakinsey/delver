package frontier

import (
	"context"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestPurgeFrontierIndexesStagingTrapEvidenceAndRediscovery(t *testing.T) {
	ctx := context.Background()
	settings := trap.Default()
	root := t.TempDir()
	s, e := OpenStore(StoreParams{Path: filepath.Join(root, "frontier"), Traps: &settings})
	require.NoError(t, e)
	defer s.Close()
	for _, uri := range []string{"http://bad.test/page", "http://good.test/page"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
	}
	require.NoError(t, s.StageDiscovery(ctx, "synthetic-stage", []message.FetcherRequest{{URI: "http://bad.test/staged"}, {URI: "http://good.test/staged", Origin: "http://bad.test/page"}}))
	_, e = s.ObserveTrap(ctx, corpusObservation(t, 150, 2, 0, 0, true))
	require.NoError(t, e)
	// Evidence belonging only to the restricted site must not leave a template
	// family or stale LSH pointers after purge.
	signature := make([]uint64, 64)
	for n := range signature {
		signature[n] = uint64(n + 1)
	}
	_, e = s.ObserveTrap(ctx, trap.Observation{URI: "http://bad.test/page", Site: "bad.test", Signature: signature, Tokens: 50, Links: 12})
	require.NoError(t, e)
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return write(tx, "meta/park_cursor", "trap/parked/bad.test/") }))
	p, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	_, e = p.Trigger("http://bad.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	s.SetProtection(p)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "bad.test"}}).Matches
	require.Error(t, s.VerifyNoMatches(ctx, match))
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://bad.test/new"}))
	require.NoError(t, s.StageDiscovery(ctx, "rediscover", []message.FetcherRequest{{URI: "http://bad.test/new"}}))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	rows, e := s.Candidates(ctx, "breadth_first", "", 10)
	require.NoError(t, e)
	require.Len(t, rows, 1)
	require.Equal(t, "http://good.test/page", rows[0].Request.URI)
}

func TestTrapRestoreCannotOverrideRestrictedQuarantine(t *testing.T) {
	root := t.TempDir()
	s, e := OpenStore(StoreParams{Path: filepath.Join(root, "db")})
	require.NoError(t, e)
	defer s.Close()
	require.NoError(t, s.db.Update(func(tx *badger.Txn) error { return write(tx, "trap/blocked/bad.test", TrapDecision{Site: "bad.test"}) }))
	p, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	_, e = p.Trigger("http://bad.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	s.SetProtection(p)
	require.ErrorIs(t, s.RestoreTrap(context.Background(), "bad.test"), protection.ErrBlocked)
}

func TestTrapObservationsCannotRecreatePurgedReferences(t *testing.T) {
	root := t.TempDir()
	settings := trap.Default()
	s, err := OpenStore(StoreParams{Path: filepath.Join(root, "db"), Traps: &settings})
	require.NoError(t, err)
	defer s.Close()
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	_, err = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	s.SetProtection(p)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	require.NoError(t, s.PurgeMatching(context.Background(), match))
	o := trap.Observation{URI: "http://allowed.test/page", Site: "allowed.test", Signature: make([]uint64, 64), Tokens: 20, Links: 20, Destinations: []string{"blocked.test", "other.test"}}
	_, err = s.ObserveTrap(context.Background(), o)
	require.NoError(t, err, "unrelated pages remain eligible for trap observation")
	require.NoError(t, s.VerifyNoMatches(context.Background(), match), "a new allowed page must not restore purged destination references")
	o.URI, o.Site = "http://blocked.test/late", "blocked.test"
	_, err = s.ObserveTrap(context.Background(), o)
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.NoError(t, s.VerifyNoMatches(context.Background(), match))
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://gateway.test/"}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.AdversarialField: features.Adversarial{Structure: &trap.Observation{Site: "gateway.test", URI: "http://gateway.test/", Signature: o.Signature, Tokens: 20}}}}
	_, err = s.ObserveGateway(context.Background(), c, features.URIs{"http://blocked.test/target"})
	require.NoError(t, err)
	require.NoError(t, s.VerifyNoMatches(context.Background(), match), "gateway observations must not restore blocked destinations")
}

func TestTrapWritesContinueThroughPolicyActivationAndCleanup(t *testing.T) {
	root := t.TempDir()
	settings := trap.Default()
	s, err := OpenStore(StoreParams{Path: filepath.Join(root, "db"), Traps: &settings})
	require.NoError(t, err)
	defer s.Close()
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var observed atomic.Int64
	done := make(chan error, 1)
	go func() {
		for ctx.Err() == nil {
			o := trap.Observation{URI: "http://allowed.test/page", Site: "allowed.test", Signature: make([]uint64, 64), Tokens: 20, Links: 20, Destinations: []string{"blocked.test", "other.test"}}
			if _, e := s.ObserveTrap(ctx, o); e != nil {
				if ctx.Err() != nil {
					done <- nil
				} else {
					done <- e
				}
				return
			}
			observed.Add(1)
		}
		done <- nil
	}()
	require.Eventually(t, func() bool { return observed.Load() >= 10 }, time.Second, time.Millisecond)
	_, err = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	fence, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, p.WaitWrites(fence))
	require.NoError(t, s.PurgeMatching(fence, match))
	before := observed.Load()
	require.Eventually(t, func() bool { return observed.Load() >= before+10 }, time.Second, time.Millisecond)
	require.NoError(t, s.VerifyNoMatches(fence, match))
	stop()
	require.NoError(t, <-done)
}

func TestPurgeVerificationPreservesAllowedDestinationsWithBlockedNamesInURLs(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, err)
	defer store.Close()
	allowed := []string{
		"http://good.test/bad.test/page",
		"http://good.test/?target=http://bad.test/",
		"http://good.test/#http://bad.test/",
		"http://good.test/path/http://bad.test/",
	}
	for _, uri := range append(append([]string{}, allowed...), "http://bad.test/blocked") {
		require.NoError(t, store.Admit(ctx, message.FetcherRequest{URI: uri}))
	}
	match := protection.NewMatcher(nil, []protection.Target{{Site: "bad.test"}}).Matches
	require.Error(t, store.VerifyNoMatches(ctx, match))
	require.NoError(t, store.PurgeMatching(ctx, match))
	require.NoError(t, store.VerifyNoMatches(ctx, match))
	expected := append([]string{}, allowed...)
	expected[2] = "http://good.test/" // Admission strips URL fragments.
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		rows, err := store.Candidates(ctx, strategy, "", 20)
		require.NoError(t, err)
		uris := make([]string, 0, len(rows))
		for _, row := range rows {
			uris = append(uris, row.Request.URI)
		}
		if strategy == "breadth_first" || strategy == "depth_first" {
			require.ElementsMatch(t, expected, uris)
		} else {
			// Host-fair passes may select one candidate from this single host.
			require.NotEmpty(t, uris)
			for _, uri := range uris {
				require.Contains(t, expected, uri)
			}
		}
	}
	// A hostname beginning with "http" remains a host key, not a URL suffix.
	require.NoError(t, store.db.Update(func(tx *badger.Txn) error {
		return write(tx, "site_reward/http-tools.bad.test", 1)
	}))
	require.Error(t, store.VerifyNoMatches(ctx, match))
	require.NoError(t, store.PurgeMatching(ctx, match))
	require.NoError(t, store.VerifyNoMatches(ctx, match))
}

func TestProtectionVerificationChecksIndexSitesAndURLDestinationsSeparately(t *testing.T) {
	store, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, err)
	defer store.Close()
	match := protection.NewMatcher(nil, []protection.Target{{Site: "bad.test"}, {Site: "2001:db8::1"}}).Matches
	for _, test := range []struct {
		name, key string
		blocked   bool
	}{
		{"query", "u/http://good.test/?target=http://bad.test/", false},
		{"destination", "u/HTTPS://bad.test/", true},
		{"indexed_site", "hs/http-tools.bad.test/1/http://good.test/", true},
		{"ipv6_site", "site_pending/2001:db8::1", true},
		{"ipv6_destination", "u/http://[2001:db8::1]/", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, store.db.Update(func(tx *badger.Txn) error { return write(tx, test.key, 1) }))
			err := store.VerifyNoMatches(context.Background(), match)
			if test.blocked {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, store.db.Update(func(tx *badger.Txn) error { return tx.Delete([]byte(test.key)) }))
		})
	}
}

func TestPurgeClearsBlockedScopeRootsWithoutDroppingDiscoveries(t *testing.T) {
	for _, refs := range []struct{ name, origin, root string }{
		{"scope", "http://source.test/", "http://blocked.test/"},
		{"origin", "http://blocked.test/", "http://root.test/"},
		{"both", "http://blocked.test/", "http://blocked.test/"},
	} {
		t.Run(refs.name, func(t *testing.T) {
			ctx := context.Background()
			params := StoreParams{Path: filepath.Join(t.TempDir(), "frontier")}
			store, err := OpenStore(params)
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			request := func(uri string) message.FetcherRequest {
				return message.FetcherRequest{URI: uri, Origin: refs.origin, ScopeRoot: refs.root, Hops: 3, Depth: 4, QueuedAt: 123456789}
			}
			require.NoError(t, store.Admit(ctx, request("http://admitted.test/page")))
			parked := []message.FetcherRequest{request("http://parked.test/page")}
			require.NoError(t, store.StageDiscovery(ctx, "parked-scope", parked))
			require.NoError(t, store.db.Update(func(tx *badger.Txn) error {
				return write(tx, "trap/blocked/parked.test", TrapDecision{Site: "parked.test"})
			}))
			_, err = store.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			staged := []message.FetcherRequest{request("http://staged.test/page")}
			require.NoError(t, store.StageDiscovery(ctx, "staged-scope", staged))
			readRequests := func() map[string]message.FetcherRequest {
				requests := map[string]message.FetcherRequest{}
				require.NoError(t, store.view(func(tx *badger.Txn) error {
					for _, prefix := range []string{"u/", "staged/", "trap/staged/"} {
						it := tx.NewIterator(badger.DefaultIteratorOptions)
						for it.Seek([]byte(prefix)); it.ValidForPrefix([]byte(prefix)); it.Next() {
							key := string(it.Item().Key())
							if prefix == "u/" {
								var candidate Candidate
								require.NoError(t, read(tx, key, &candidate))
								requests[key] = candidate.Request
							} else {
								var request message.FetcherRequest
								require.NoError(t, read(tx, key, &request))
								requests[key] = request
							}
						}
						it.Close()
					}
					return nil
				}))
				return requests
			}
			before := readRequests()
			require.Len(t, before, 3)
			counts, err := store.Counts()
			require.NoError(t, err)
			match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
			require.Error(t, store.VerifyNoMatches(ctx, match))
			require.NoError(t, store.PurgeMatching(ctx, match))
			require.NoError(t, store.VerifyNoMatches(ctx, match))
			for key, request := range before {
				if match(request.Origin) {
					request.Origin = ""
				}
				if match(request.ScopeRoot) {
					request.ScopeRoot = ""
				}
				before[key] = request
			}
			require.Equal(t, before, readRequests())
			// Original delivery receipts prevent replay from restoring old fields.
			require.NoError(t, store.StageDiscovery(ctx, "parked-scope", parked))
			require.NoError(t, store.StageDiscovery(ctx, "staged-scope", staged))
			require.NoError(t, store.Close())
			store, err = OpenStore(params)
			require.NoError(t, err)
			require.NoError(t, store.PurgeMatching(ctx, match))
			require.NoError(t, store.VerifyNoMatches(ctx, match))
			require.Equal(t, before, readRequests())
			afterCounts, err := store.Counts()
			require.NoError(t, err)
			require.Equal(t, counts, afterCounts)
		})
	}
}

func TestPurgeRemovesParkedDiscoveriesAndTheirReceipts(t *testing.T) {
	ctx := context.Background()
	store, e := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
	require.NoError(t, e)
	defer store.Close()
	require.NoError(t, store.StageDiscovery(ctx, "parked-source", []message.FetcherRequest{{URI: "http://blocked.test/a"}, {URI: "http://blocked.test/b"}, {URI: "http://good.test/page", Origin: "http://blocked.test/from"}}))
	require.NoError(t, store.db.Update(func(tx *badger.Txn) error {
		return write(tx, "trap/blocked/blocked.test", TrapDecision{Site: "blocked.test"})
	}))
	_, e = store.DrainDiscovery(ctx, 128)
	require.NoError(t, e)
	counts, e := store.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 2, counts["trap_parked"])
	require.Zero(t, counts["deferred_discoveries"])
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	require.NoError(t, store.PurgeMatching(ctx, match))
	require.NoError(t, store.VerifyNoMatches(ctx, match))
	require.NoError(t, store.PurgeMatching(ctx, match))
	counts, e = store.Counts()
	require.NoError(t, e)
	require.Zero(t, counts["trap_parked"])
	require.EqualValues(t, 1, counts["pending_and_active"])
	require.NoError(t, store.db.View(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.PrefetchValues = false
		it := tx.NewIterator(options)
		defer it.Close()
		it.Seek([]byte("discovery/"))
		require.False(t, it.ValidForPrefix([]byte("discovery/")), "purged receipt remains")
		return nil
	}))
}
