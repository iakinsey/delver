package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestNativeKnownDiscoveryKeepsUniqueWorkAndReplayAtFullCapacity(t *testing.T) {
	ctx := context.Background()
	p := StoreParams{Path: t.TempDir(), MaxPending: 2}
	s, err := OpenStore(p)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	for _, uri := range []string{"http://known.test/page", "http://held.test/page"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 3}))
	}
	activateOriginFixture(t, s)
	requests := []message.FetcherRequest{
		{URI: "http://KNOWN.test/page#fragment", Depth: 3},
		{URI: "http://unique.test/page", Depth: 2},
	}
	require.NoError(t, s.StageDiscovery(ctx, "mixed", requests))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 2, counts["pending_and_active"])
	require.EqualValues(t, 1, counts["deferred_discoveries"])
	marker := fmt.Sprintf("discovery/%x/%08d", sha256.Sum256([]byte("mixed")), 0)
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var n int
		require.NoError(t, read(tx, marker, &n))
		require.Equal(t, 1, n)
		_, err := tx.Get([]byte(fmt.Sprintf("staged/%x/%08d", sha256.Sum256([]byte("mixed")), 0)))
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		return nil
	}))
	require.NoError(t, s.Close())
	s, err = OpenStore(p)
	require.NoError(t, err)
	require.NoError(t, s.StageDiscovery(ctx, "mixed", requests))
	rows, _, err := s.Pending(ctx, "", 2)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: rows[0].Request, Success: true}))
	n, err := s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	counts, err = s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 3, counts["admitted"])
	require.Zero(t, counts["deferred_discoveries"])
}

func TestNativeKnownDiscoveryOversizedMergeFallsBackWithoutLosingWork(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	s := admissionStore(t, StoreParams{CacheBudgetMB: 32, RepeatedPages: &settings})
	// A small real transaction ceiling injects a merge overflow while retaining
	// enough room for the original discovery chunk. No production knob changes.
	// Reopen before activation, so there is no pinned native read view to retire.
	require.NoError(t, s.db.Close())
	var err error
	s.db, err = badger.Open(frontierOptions(s.params.Path, 32).WithMemTableSize(256 << 10))
	require.NoError(t, err)
	requests := make([]message.FetcherRequest, 128)
	for i := range requests {
		requests[i] = message.FetcherRequest{URI: fmt.Sprintf("http://known.test/%03d", i), Origin: "http://source.test/", ScopeRoot: "http://root.test/" + strings.Repeat("r", 200), Depth: 2}
		require.NoError(t, s.Admit(ctx, requests[i]))
	}
	activateOriginFixture(t, s)
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var c Candidate
		require.NoError(t, s.readCandidate(tx, requests[0].URI, &c))
		raw, err := json.Marshal(c)
		require.NoError(t, err)
		require.Less(t, len(raw), 1024, "the fixture needs inline canonical values")
		require.Greater(t, int64(len(raw)*len(requests)), s.db.MaxBatchSize())
		return nil
	}))
	for i := range requests {
		requests[i].Origin, requests[i].ScopeRoot = "", ""
	}
	require.NoError(t, s.StageDiscovery(ctx, "oversized-merges", requests))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, len(requests), counts["deferred_discoveries"], "the entire merge transaction must roll back before the legacy staged transfer")
	require.NoError(t, s.StageDiscovery(ctx, "oversized-merges", requests))
	for pass := 0; pass < 4; pass++ {
		_, err := s.DrainDiscovery(ctx, 128)
		require.NoError(t, err)
	}
	counts, err = s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["deferred_discoveries"])
	require.EqualValues(t, len(requests), counts["admitted"])
	for _, request := range requests {
		require.NoError(t, s.db.View(func(tx *badger.Txn) error {
			var c Candidate
			require.NoError(t, s.readCandidate(tx, request.URI, &c))
			require.True(t, c.NormalPinned)
			require.Equal(t, 2, c.Request.Depth)
			return nil
		}))
	}
}

func TestNativeKnownDiscoveryChunkFailureRollsBackProvenanceAndReceipt(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	s := admissionStore(t, StoreParams{RepeatedPages: &settings})
	requests := []message.FetcherRequest{
		{URI: "http://known.test/a", Origin: "http://source.test/", Depth: 2},
		{URI: "http://known.test/b", Origin: "http://source.test/", Depth: 2},
	}
	for _, r := range requests {
		require.NoError(t, s.Admit(ctx, r))
	}
	activateOriginFixture(t, s)
	var brokenKey []byte
	var original []byte
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		model := originCatalogModel{}
		id, _, err := model.lookupCandidate(tx, requests[1].URI)
		require.NoError(t, err)
		brokenKey = catalogID("mc/url/", id)
		item, err := tx.Get(brokenKey)
		require.NoError(t, err)
		original, err = item.ValueCopy(nil)
		require.NoError(t, err)
		return tx.Set(brokenKey, []byte("invalid synthetic record"))
	}))
	for i := range requests {
		requests[i].Origin = "" // would pin the first URL to normal priority
	}
	require.Error(t, s.StageDiscovery(ctx, "fault", requests))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var first Candidate
		require.NoError(t, s.readCandidate(tx, requests[0].URI, &first))
		require.False(t, first.NormalPinned)
		_, err := tx.Get([]byte(fmt.Sprintf("discovery/%x/%08d", sha256.Sum256([]byte("fault")), 0)))
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		return nil
	}))
	require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Set(brokenKey, original) }))
	require.NoError(t, s.StageDiscovery(ctx, "fault", requests))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["deferred_discoveries"])
}

func TestNativeKnownDiscoveryCannotRecreateBlockedSourceReferences(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	s := admissionStore(t, StoreParams{RepeatedPages: &settings})
	policy, err := protection.Open(t.TempDir() + "/protection.sqlite")
	require.NoError(t, err)
	defer policy.Close()
	s.SetProtection(policy)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://allowed.test/page", Origin: "http://blocked.test/"}))
	activateOriginFixture(t, s)
	require.NoError(t, policy.Update(policy.Configuration().Revision, []protection.List{{ID: "test", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "blocked.test", Domain: true}}}}, policy.Configuration().Rules))
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.ErrorIs(t, s.StageDiscovery(ctx, "late", []message.FetcherRequest{{URI: "http://allowed.test/page", Origin: "http://blocked.test/"}}), protection.ErrChanged)
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	require.NoError(t, s.StageDiscovery(ctx, "late", []message.FetcherRequest{{URI: "http://allowed.test/page"}}))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
}

func TestNativeKnownDiscoveryMatchesExistingAdmissionDecisions(t *testing.T) {
	for _, state := range []string{"pending", "reserved", "dispatched", "completed", "failed", "dedup", "retry_wait", "excluded", "old_exclusion"} {
		for _, better := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/better=%v", state, better), func(t *testing.T) {
				ctx := context.Background()
				s := admissionStore(t, StoreParams{})
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://known.test/page", Depth: 3}))
				activateOriginFixture(t, s)
				var existing Candidate
				require.NoError(t, s.update(func(tx *badger.Txn) error {
					require.NoError(t, s.readCandidate(tx, "http://known.test/page", &existing))
					existing.State = state
					if state == "old_exclusion" {
						existing.State, existing.ExclusionPolicy = "excluded", "previous-policy"
					} else if state == "excluded" {
						existing.ExclusionPolicy = s.exclusionPolicy
					}
					if state == "completed" || state == "failed" || state == "dedup" {
						existing.Terminal = s.clockNow().UnixNano()
					}
					return s.writeCandidate(tx, existing)
				}))
				request := message.FetcherRequest{URI: existing.Request.URI, Depth: 3}
				if better {
					request.Depth = 1
				}
				// The oracle is the existing, unmodified admission transition.
				// Its transaction is discarded: only no-op transitions may coalesce.
				tx := s.db.NewTransaction(true)
				used := false
				err := s.admitTx(tx, request, &used)
				var expected Candidate
				if err == nil {
					require.NoError(t, s.readCandidate(tx, request.URI, &expected))
				}
				tx.Discard()
				mustStage := err != nil || used || expected.State != existing.State || expected.Terminal != existing.Terminal || expected.Request != existing.Request
				require.NoError(t, s.StageDiscovery(ctx, "discovery", []message.FetcherRequest{request}))
				counts, err := s.Counts()
				require.NoError(t, err)
				if mustStage {
					require.EqualValues(t, 1, counts["deferred_discoveries"])
				} else {
					require.Zero(t, counts["deferred_discoveries"])
				}
				require.NoError(t, s.db.View(func(tx *badger.Txn) error {
					var actual Candidate
					require.NoError(t, s.readCandidate(tx, request.URI, &actual))
					require.Equal(t, existing, actual, "staging must not reactivate or alter better paths")
					return nil
				}))
			})
		}
	}
}

func TestNativeKnownDiscoveryMergesIndependentNormalProvenance(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	s := admissionStore(t, StoreParams{RepeatedPages: &settings})
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://known.test/page", Origin: "http://source.test/page", Depth: 2}))
	activateOriginFixture(t, s)
	var before Candidate
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		require.NoError(t, s.readCandidate(tx, "http://known.test/page", &before))
		require.NoError(t, s.schedule(tx, before, true))
		before.Repeated = true
		require.NoError(t, s.writeCandidate(tx, before))
		return s.schedule(tx, before, false)
	}))
	require.NoError(t, s.StageDiscovery(ctx, "normal-source", []message.FetcherRequest{{URI: before.Request.URI, Depth: 2}}))
	require.NoError(t, s.db.View(func(tx *badger.Txn) error {
		var after Candidate
		require.NoError(t, s.readCandidate(tx, before.Request.URI, &after))
		require.True(t, after.NormalPinned)
		require.False(t, after.Repeated)
		require.Equal(t, before.Sequence, after.Sequence)
		require.Equal(t, before.Request, after.Request)
		return nil
	}))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["deferred_discoveries"])
	page, err := s.ScanCandidates(ctx, "breadth_first", ScanCursor{}, 8)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
	require.False(t, page.Candidates[0].Repeated)
}
