package frontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/repetition"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestNativeDeliveryRestoreOwnsResponseAndFreshProvenanceAcrossRestart(t *testing.T) {
	for _, previous := range []string{"missing", "pending", "reserved", "dispatched", "retry_wait", "completed"} {
		t.Run(previous, func(t *testing.T) {
			ctx := context.Background()
			params := retryParams(t.TempDir())
			s, err := OpenStore(params)
			require.NoError(t, err)
			uri := "http://delivery-restoration.test/"
			if previous != "missing" {
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
				rows, _, err := s.Pending(ctx, "", 1)
				require.NoError(t, err)
				c := rows[0]
				if previous != "pending" {
					c, err = s.Reserve(ctx, c)
					require.NoError(t, err)
				}
				if previous == "dispatched" || previous == "retry_wait" || previous == "completed" {
					require.NoError(t, s.Published(c))
				}
				if previous == "retry_wait" {
					require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Retryable: true, FailureClass: "timeout"}))
				}
				if previous == "completed" {
					require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}))
				}
			}
			require.NoError(t, s.Close())
			source, err := OpenMigrationSource(params)
			require.NoError(t, err)
			request := message.FetcherRequest{URI: uri, RequestID: "native-request", FrontierGeneration: "native-generation", Depth: 4, Hops: 2, Attempt: 1, QueuedAt: 100}
			require.NoError(t, source.RestoreNativeDelivery(ctx, "job", "native-message", request))
			var current Candidate
			require.NoError(t, source.store.view(func(tx *badger.Txn) error { return source.store.readCandidate(tx, uri, &current) }))
			require.Equal(t, "dispatched", current.State)
			require.Zero(t, current.Terminal)
			require.Equal(t, request.RequestID, current.Request.RequestID)
			before, err := source.store.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 1, before["pending_and_active"])
			require.Zero(t, before["reserved"])
			require.Zero(t, before["retry_pending"])
			require.NoError(t, source.ReconcileNativeVisitedForJob(ctx, "job", []string{uri}))
			fresh := request
			fresh.Attempt = 0
			retire, err := source.StageNativePending(ctx, "job", "page", []NativePendingRestore{{Request: fresh}})
			require.NoError(t, err)
			require.Equal(t, []bool{false}, retire, "fresh provenance must not suppress the restored delivery")
			require.NoError(t, source.Close())
			source, err = OpenMigrationSource(params)
			require.NoError(t, err)
			defer source.Close()
			request.QueuedAt++ // Reconstructed timestamps are not delivery identity.
			require.NoError(t, source.RestoreNativeDelivery(ctx, "job", "native-message", request))
			require.ErrorContains(t, source.RestoreNativeDelivery(ctx, "job", "different-message", request), "conflicting native deliveries")
			require.NoError(t, source.store.view(func(tx *badger.Txn) error {
				var got Candidate
				require.NoError(t, source.store.readCandidate(tx, uri, &got))
				require.Equal(t, current, got)
				return nil
			}))
			// The ordinary outcome reducer still owns completion and its metrics.
			require.NoError(t, source.ReconcileOutcome(ctx, message.FetcherResponse{FetcherRequest: current.Request, Success: true, HTTPCode: 200}))
			after, err := source.store.Counts()
			require.NoError(t, err)
			require.Zero(t, after["pending_and_active"])
			require.Equal(t, before["terminal_outcomes"]+1, after["terminal_outcomes"])
		})
	}
}

func TestNativeRetryRestoreKeepsDueTimeAndDoesNotAdvanceAttemptTwice(t *testing.T) {
	ctx := context.Background()
	params := retryParams(t.TempDir())
	store, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	now := time.Now()
	source.store.clock = func() time.Time { return now }
	request := message.FetcherRequest{URI: "http://restored-retry.test/", RequestID: "retry-input", FrontierGeneration: "retry-generation", Attempt: 2}
	due := now.Add(time.Minute).UnixNano()
	require.NoError(t, source.RestoreNativeRetry(ctx, "job", "retry-message", request, due))
	require.NoError(t, source.RestoreNativeRetry(ctx, "job", "retry-message", request, due))
	require.NoError(t, source.ReconcileNativeVisitedForJob(ctx, "job", []string{request.URI}))
	require.NoError(t, source.store.DrainRetries(ctx, 128))
	rows, _, err := source.store.Pending(ctx, "", 128)
	require.NoError(t, err)
	require.Empty(t, rows, "retry became runnable before its persisted due time")
	now = now.Add(2 * time.Minute)
	require.NoError(t, source.store.DrainRetries(ctx, 128))
	require.NoError(t, source.store.DrainRetries(ctx, 128))
	rows, _, err = source.store.Pending(ctx, "", 128)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, request.Attempt, rows[0].Request.Attempt)
	counts, err := source.store.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["retry_pending"])
	require.EqualValues(t, 1, counts["pending_and_active"])
}

func TestNativeVisitedRestoreKeepsUnvisitedBacklogAndCurrentOutcomes(t *testing.T) {
	for _, canonical := range []bool{false, true} {
		for _, state := range []string{"pending", "reserved", "dispatched", "retry_wait", "completed"} {
			t.Run(fmt.Sprintf("canonical=%t/%s", canonical, state), func(t *testing.T) {
				ctx := context.Background()
				params := retryParams(t.TempDir())
				params.MaxPending, params.MaxPendingPerOrigin = 1, 1
				s, err := OpenStore(params)
				require.NoError(t, err)
				const visited = "http://restore.test/visited"
				const unvisited = "http://restore.test/unvisited"
				const newVisit = "http://new-visited.test/"
				require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: visited, Depth: 3, Hops: 1}))
				rows, _, err := s.Pending(ctx, "", 1)
				require.NoError(t, err)
				c := rows[0]
				if state != "pending" {
					c, err = s.Reserve(ctx, c)
					require.NoError(t, err)
				}
				if state == "dispatched" || state == "retry_wait" || state == "completed" {
					require.NoError(t, s.Published(c))
				}
				if state == "retry_wait" {
					require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Retryable: true, FailureClass: "timeout"}))
				}
				if state == "completed" {
					require.NoError(t, s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}))
				}
				// Stage both before catalog activation so retained duplicate work
				// exists even when the selected catalog coalesces new discoveries.
				require.NoError(t, s.StageDiscovery(ctx, "retained-backlog", []message.FetcherRequest{{URI: visited, Depth: 3, Hops: 1}, {URI: unvisited}}))
				if canonical {
					activateOriginFixture(t, s)
					compactOriginFixture(t, s, 128)
				}
				var old Candidate
				require.NoError(t, s.view(func(tx *badger.Txn) error { return s.readCandidate(tx, visited, &old) }))
				before, err := s.Counts()
				require.NoError(t, err)
				require.NoError(t, s.Close())
				source, err := OpenMigrationSource(params)
				require.NoError(t, err)
				require.NoError(t, source.ReconcileNativeVisited(ctx, []string{visited, newVisit}))
				var restored Candidate
				require.NoError(t, source.store.view(func(tx *badger.Txn) error { return source.store.readCandidate(tx, visited, &restored) }))
				require.Equal(t, old.Sequence, restored.Sequence)
				require.Equal(t, old.Request, restored.Request)
				if state == "completed" {
					require.Equal(t, old, restored)
				} else {
					require.Equal(t, "dedup", restored.State)
					require.NotZero(t, restored.Terminal)
				}
				after, err := source.store.Counts()
				require.NoError(t, err)
				require.Zero(t, after["pending_and_active"])
				require.Zero(t, after["reserved"])
				require.Zero(t, after["retry_pending"])
				require.Equal(t, before["terminal_outcomes"], after["terminal_outcomes"], "a receipt is not a fabricated HTTP outcome")
				require.Equal(t, before["unique_html"], after["unique_html"])
				require.NoError(t, source.Close())
				source, err = OpenMigrationSource(params)
				require.NoError(t, err)
				require.NoError(t, source.ReconcileNativeVisited(ctx, []string{visited, newVisit}))
				replayed, err := source.store.Counts()
				require.NoError(t, err)
				require.Equal(t, after, replayed, "replay must not consume more identity or budget credit")
				require.NoError(t, source.Close())
				s, err = OpenStore(params)
				require.NoError(t, err)
				defer s.Close()
				_, err = s.DrainDiscovery(ctx, 128)
				require.NoError(t, err)
				for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
					candidates, err := s.Candidates(ctx, strategy, "", 128)
					require.NoError(t, err)
					require.Len(t, candidates, 1, strategy)
					require.Equal(t, unvisited, candidates[0].Request.URI, strategy)
				}
			})
		}
	}
}

func TestNativeVisitedRestoreIsAtomicOnCounterFailureAndLateBlock(t *testing.T) {
	for _, mode := range []string{"counter", "late-block"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			params := StoreParams{Path: t.TempDir()}
			s, err := OpenStore(params)
			require.NoError(t, err)
			const oldURI = "http://old.test/"
			const newURI = "http://new.test/"
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: oldURI}))
			require.NoError(t, s.Close())
			source, err := OpenMigrationSource(params)
			require.NoError(t, err)
			defer source.Close()
			var blockError error
			if mode == "counter" {
				require.NoError(t, source.store.update(func(tx *badger.Txn) error { return write(tx, "site_pending/old.test", 0) }))
			} else {
				policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
				require.NoError(t, err)
				defer policy.Close()
				source.SetProtection(policy)
				var once sync.Once
				source.store.clock = func() time.Time {
					once.Do(func() { _, blockError = policy.Trigger(newURI, "synthetic", "crawl", "run", 0) })
					return time.Unix(100, 0)
				}
			}
			before, err := source.store.Counts()
			require.NoError(t, err)
			err = source.ReconcileNativeVisited(ctx, []string{newURI, oldURI})
			require.Error(t, err)
			if mode == "late-block" {
				require.ErrorIs(t, blockError, protection.ErrBlocked)
				require.True(t, errors.Is(err, protection.ErrChanged) || errors.Is(err, protection.ErrBlocked), err)
			}
			after, err := source.store.Counts()
			require.NoError(t, err)
			require.True(t, reflect.DeepEqual(before, after), "partial restore changed counters")
			require.NoError(t, source.store.view(func(tx *badger.Txn) error {
				var c Candidate
				require.ErrorIs(t, source.store.readCandidate(tx, newURI, &c), badger.ErrKeyNotFound)
				return nil
			}))
		})
	}
}

func TestNativeVisitedRestoreProtectsReferencesAndConsumedBudgets(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir(), MaxURLs: 2, MaxURLsPerOrigin: 2}
	s, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://allowed.test/", Origin: "http://blocked.test/", ScopeRoot: "http://blocked.test/root"}))
	require.NoError(t, s.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	source.SetProtection(policy)
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.ErrorIs(t, source.ReconcileNativeVisited(ctx, []string{"http://blocked.test/"}), protection.ErrBlocked)
	require.NoError(t, source.ReconcileNativeVisited(ctx, []string{"http://allowed.test/", "http://new.test/"}))
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var c Candidate
		require.NoError(t, source.store.readCandidate(tx, "http://allowed.test/", &c))
		require.Empty(t, c.Request.Origin)
		require.Empty(t, c.Request.ScopeRoot)
		var budget int
		require.NoError(t, read(tx, "budget/total", &budget))
		require.Equal(t, 2, budget)
		return nil
	}))
	require.NoError(t, source.ReconcileNativeVisited(ctx, []string{"http://new.test/"}))
	require.NoError(t, source.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	defer s.Close()
	require.ErrorIs(t, s.Admit(ctx, message.FetcherRequest{URI: "http://another.test/"}), ErrRejected)
}

func TestNativePendingRestorePreservesCapacityBacklogAndReplays(t *testing.T) {
	for _, canonical := range []bool{false, true} {
		t.Run(fmt.Sprint(canonical), func(t *testing.T) {
			ctx := context.Background()
			params := StoreParams{Path: t.TempDir(), MaxPending: 1, MaxPendingPerOrigin: 1}
			s, err := OpenStore(params)
			require.NoError(t, err)
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "http://pending.test/old"}))
			require.NoError(t, s.StageDiscovery(ctx, "old-backlog", []message.FetcherRequest{{URI: "http://unrelated.test/staged"}}))
			if canonical {
				activateOriginFixture(t, s)
				compactOriginFixture(t, s, 128)
			}
			require.NoError(t, s.Close())
			source, err := OpenMigrationSource(params)
			require.NoError(t, err)
			entries := []NativePendingRestore{
				{Request: message.FetcherRequest{URI: "http://pending.test/old", RequestID: "old-delivery", FrontierGeneration: "old-generation", QueuedAt: 123, Depth: 2, Hops: 1}},
				{Request: message.FetcherRequest{URI: "http://new.test/one", Depth: 4, Hops: 2}},
				{Request: message.FetcherRequest{URI: "http://new.test/two", Depth: 3, Hops: 2}},
			}
			flags, err := source.StageNativePending(ctx, "restore-job", "chunk", entries)
			require.NoError(t, err)
			require.Equal(t, []bool{true, true, true}, flags)
			before, err := source.store.Counts()
			require.NoError(t, err)
			require.Zero(t, before["pending_and_active"])
			require.EqualValues(t, 4, before["deferred_discoveries"])
			require.NoError(t, source.Close())
			source, err = OpenMigrationSource(params)
			require.NoError(t, err)
			entries[0].Request.QueuedAt++ // A reconstructed nonleased timestamp is not identity.
			_, err = source.StageNativePending(ctx, "restore-job", "chunk", entries)
			require.NoError(t, err)
			after, err := source.store.Counts()
			require.NoError(t, err)
			require.Equal(t, before, after)
			changed := append([]NativePendingRestore(nil), entries...)
			changed[0].Request.Depth++
			_, err = source.StageNativePending(ctx, "restore-job", "chunk", changed)
			require.ErrorContains(t, err, "changed during replay")
			staged, err := source.ReadStagedMigrationPage(ctx, "", 128)
			require.NoError(t, err)
			require.Len(t, staged.Entries, 4)
			for _, e := range staged.Entries {
				require.Empty(t, e.Request.RequestID)
				require.Empty(t, e.Request.FrontierGeneration)
			}
			require.NoError(t, source.Close())
			s, err = OpenStore(params)
			require.NoError(t, err)
			defer s.Close()
			_, err = s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			counts, err := s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 1, counts["pending_and_active"])
			require.EqualValues(t, 3, counts["deferred_discoveries"])
		})
	}
}

func TestNativePendingRestoreKeepsAlreadyRestoredDeliveryOwnership(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	s, err := OpenStore(params)
	require.NoError(t, err)
	const uri = "http://delivery.test/"
	c := reserveURL(t, s, uri)
	require.NoError(t, s.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	defer source.Close()
	require.NoError(t, source.store.update(func(tx *badger.Txn) error {
		return write(tx, nativeRestoreOwnedKey("job", uri), "hashed-delivery-identity")
	}))
	flags, err := source.StageNativePending(ctx, "job", "fresh-provenance", []NativePendingRestore{{Request: message.FetcherRequest{URI: uri}}})
	require.NoError(t, err)
	require.Equal(t, []bool{false}, flags)
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var current Candidate
		require.NoError(t, source.store.readCandidate(tx, uri, &current))
		require.Equal(t, c.Request.RequestID, current.Request.RequestID)
		require.Equal(t, "dispatched", current.State)
		return nil
	}))
}

func TestNativeDeliveryStatePreservesProvenanceAndNormalPriority(t *testing.T) {
	ctx := context.Background()
	params := retryParams(t.TempDir())
	initial, e := OpenStore(params)
	require.NoError(t, e)
	require.NoError(t, initial.Close())
	policy, e := protection.Open(filepath.Join(t.TempDir(), "protection.sqlite"))
	require.NoError(t, e)
	defer policy.Close()
	source, e := OpenMigrationSource(params)
	require.NoError(t, e)
	source.SetProtection(policy)
	request := message.FetcherRequest{URI: "https://delivery-state.test/page", Origin: "https://source-state.test/page", RequestID: "delivery-request", FrontierGeneration: "delivery-generation", Attempt: 2, Depth: 4, Hops: 2}
	state := NativeSchedulingState{Origins: []int64{9007199254740993, 42}, Repeated: true}
	due := time.Now().Add(time.Minute).UnixNano()
	for n := 0; n < 2; n++ {
		require.NoError(t, source.RestoreNativeRetryState(ctx, "job", "delivery", request, due, state))
	}
	require.NoError(t, source.Close())
	source, e = OpenMigrationSource(params)
	require.NoError(t, e)
	defer source.Close()
	source.SetProtection(policy)
	require.NoError(t, source.RestoreNativeRetryState(ctx, "job", "delivery", request, due, state))
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var c Candidate
		require.NoError(t, source.store.readCandidate(tx, request.URI, &c))
		require.Equal(t, state.Origins, c.Origins)
		require.True(t, c.Repeated)
		require.False(t, c.NormalPinned)
		require.Equal(t, "retry_wait", c.State)
		require.Equal(t, due, c.NextAttempt)
		return nil
	}))
	changed := state
	changed.NormalPinned = true
	require.Error(t, source.RestoreNativeRetryState(ctx, "job", "delivery", request, due, changed))
	// Independent normal provenance stays normal even if another retained source
	// was repeated. This concerns priority only; no URL is discarded.
	second := request
	second.URI = "https://normal-delivery-state.test/page"
	second.RequestID = "normal-request"
	require.NoError(t, source.RestoreNativeDeliveryState(ctx, "job", "normal-delivery", second, changed))
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var c Candidate
		require.NoError(t, source.store.readCandidate(tx, second.URI, &c))
		require.True(t, c.NormalPinned)
		require.False(t, c.Repeated)
		require.Equal(t, state.Origins, c.Origins)
		return nil
	}))
}

func TestNativePendingProvenanceUsesLegacyReadableStaging(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(fmt.Sprint(pinned), func(t *testing.T) { testNativePendingProvenance(t, pinned) })
	}
}
func testNativePendingProvenance(t *testing.T, pinned bool) {
	ctx := context.Background()
	settings := repetition.Default()
	params := StoreParams{Path: t.TempDir(), MaxPending: 1, MaxPendingPerOrigin: 1, RepeatedPages: &settings}
	initial, e := OpenStore(params)
	require.NoError(t, e)
	require.NoError(t, initial.Close())
	policy, e := protection.Open(filepath.Join(t.TempDir(), "protection.sqlite"))
	require.NoError(t, e)
	defer policy.Close()
	source, e := OpenMigrationSource(params)
	require.NoError(t, e)
	source.SetProtection(policy)
	ids := []int64{9007199254740993, 42}
	rows := []ReplayDetectorRecord{}
	for n, id := range ids {
		uri := fmt.Sprintf("https://parent-%d.test/page", n)
		page := repeatedPage{ID: id, URI: uri, Site: fmt.Sprintf("parent-%d.test", n), Epoch: repetition.SettingsEpoch(settings)}
		raw, _ := json.Marshal(page)
		rows = append(rows, ReplayDetectorRecord{Key: fmt.Sprintf("repeated/source/%020d", id), Value: raw}, ReplayDetectorRecord{Key: "repeated/page/" + repeatedPageKey(uri), Value: raw})
	}
	require.NoError(t, source.RestoreNativeEvidence(ctx, "fixture", "sources", rows))
	entries := []NativePendingRestore{{Request: message.FetcherRequest{URI: "https://pending-state.test/page", Origin: "https://parent-0.test/page", Depth: 4, Hops: 2}, Origins: ids, NormalPinned: pinned}}
	for n := 0; n < 2; n++ {
		flags, e := source.StageNativePending(ctx, "restore", "page", entries)
		require.NoError(t, e)
		require.Equal(t, []bool{true}, flags)
	}
	count, e := source.DeferredCount(ctx)
	require.NoError(t, e)
	expected := 2
	if pinned {
		expected++
	}
	require.EqualValues(t, expected, count)
	page, e := source.ReadStagedMigrationPage(ctx, "", 128)
	require.NoError(t, e)
	stagedOrigins := map[string]bool{}
	for _, entry := range page.Entries {
		stagedOrigins[entry.Request.Origin] = true
	}
	require.True(t, stagedOrigins["https://parent-0.test/page"])
	require.True(t, stagedOrigins["https://parent-1.test/page"])
	require.Equal(t, pinned, stagedOrigins[""])
	// Resume with the ordinary legacy store. It reads only its existing request
	// format; the native provenance wrapper is not involved after cutover.
	require.NoError(t, source.Close())
	legacy, e := OpenStore(params)
	require.NoError(t, e)
	defer legacy.Close()
	legacy.SetProtection(policy)
	for n := 0; n < 5; n++ {
		_, e = legacy.DrainDiscovery(ctx, 128)
		require.NoError(t, e)
	}
	require.NoError(t, legacy.view(func(tx *badger.Txn) error {
		var c Candidate
		require.NoError(t, legacy.readCandidate(tx, entries[0].Request.URI, &c))
		require.Equal(t, pinned, c.NormalPinned)
		require.False(t, c.Repeated)
		// Legacy normal pinning can omit redundant classifier IDs. The
		// original source discoveries above and graph edges remain durable.
		if !pinned {
			require.ElementsMatch(t, ids, c.Origins)
		}
		require.Equal(t, 4, c.Request.Depth)
		require.Equal(t, 2, c.Request.Hops)
		return nil
	}))
	counts, e := legacy.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 1, counts["pending_and_active"])
	require.Zero(t, counts["deferred_discoveries"])
}
