package frontier

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestAtomicDiscoverySingleRecordCommitsReceiptWithAdmission(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint(native), func(t *testing.T) {
			s := admissionStore(t, StoreParams{MaxPending: 8})
			if native {
				activateOriginFixture(t, s)
			}
			ctx := context.Background()
			require.NoError(t, s.StageDiscovery(ctx, "single", admissionRequests(1, "")))
			before := s.db.MaxVersion()
			count, err := s.DrainDiscovery(ctx, 1)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			require.Equal(t, before+1, s.db.MaxVersion())
			counts, err := s.Counts()
			require.NoError(t, err)
			require.Zero(t, counts["deferred_discoveries"])
			require.NoError(t, s.StageDiscovery(ctx, "single", admissionRequests(1, "")))
			count, err = s.DrainDiscovery(ctx, 1)
			require.NoError(t, err)
			require.Zero(t, count)
		})
	}
}

func TestAtomicDiscoverySingleCommitAndRestart(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprint(repeated), func(t *testing.T) {
			ctx := context.Background()
			params := StoreParams{Path: t.TempDir(), MaxPending: 4096}
			if repeated {
				settings := repetition.Default()
				params.RepeatedPages = &settings
			}
			s, err := OpenStore(params)
			require.NoError(t, err)
			requests := admissionRequests(128, "")
			require.NoError(t, s.StageDiscovery(ctx, "atomic", requests))
			before := s.db.MaxVersion()
			count, err := s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			require.Equal(t, 128, count)
			require.EqualValues(t, 1, s.db.MaxVersion()-before, "admission and receipts must commit together")
			counts, err := s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 128, counts["admitted"])
			require.Zero(t, counts["deferred_discoveries"])
			require.NoError(t, s.Close())
			s, err = OpenStore(params)
			require.NoError(t, err)
			defer s.Close()
			require.NoError(t, s.StageDiscovery(ctx, "atomic", requests))
			_, err = s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			after, err := s.Counts()
			require.NoError(t, err)
			require.Equal(t, counts["admitted"], after["admitted"])
			require.Zero(t, after["deferred_discoveries"])
		})
	}
}

func TestAtomicDiscoveryReceiptFailureRollsBackAndRecovers(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir(), MaxPending: 8}
	s, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, s.StageDiscovery(ctx, "fault", admissionRequests(2, "")))
	marker := fmt.Sprintf("discovery/%x/%08d", sha256.Sum256([]byte("fault")), 0)
	require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, marker, 0) }))
	before := s.db.MaxVersion()
	_, err = s.DrainDiscovery(ctx, 2)
	require.Error(t, err)
	require.Contains(t, err.Error(), "discovery chunk count")
	require.Equal(t, before, s.db.MaxVersion())
	counts, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["admitted"])
	require.EqualValues(t, 2, counts["deferred_discoveries"])
	require.NoError(t, s.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, marker, 2) }))
	count, err := s.DrainDiscovery(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	counts, err = s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 2, counts["admitted"])
	require.Zero(t, counts["deferred_discoveries"])
}

func TestAtomicDiscoveryCapacityDeferralPreservesAllWork(t *testing.T) {
	ctx := context.Background()
	s := admissionStore(t, StoreParams{MaxPending: 8, MaxPendingPerOrigin: 1})
	requests := admissionRequests(2, "same.test")
	require.NoError(t, s.StageDiscovery(ctx, "capacity", requests))
	entries := make([]discoveryEntry, len(requests))
	for n, r := range requests {
		entries[n] = discoveryEntry{request: r, key: fmt.Sprintf("staged/%x/%08d", sha256.Sum256([]byte("capacity")), n)}
	}
	before := s.db.MaxVersion()
	count, handled, err := s.commitDiscoveryWindow(ctx, entries, "")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, 1, count)
	require.Equal(t, before+1, s.db.MaxVersion())
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["admitted"])
	require.EqualValues(t, 1, counts["deferred_discoveries"])
	count, err = s.DrainDiscovery(ctx, 2)
	require.NoError(t, err)
	require.Zero(t, count)
	counts, err = s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["admitted"])
	require.EqualValues(t, 1, counts["deferred_discoveries"])
}

func TestAtomicDiscoveryAuthoritativeRejectionRollsBack(t *testing.T) {
	ctx := context.Background()
	s := admissionStore(t, StoreParams{MaxPending: 8, MaxURLs: 1})
	requests := admissionRequests(2, "")
	require.NoError(t, s.StageDiscovery(ctx, "reject", requests))
	entries := make([]discoveryEntry, len(requests))
	for n, r := range requests {
		entries[n] = discoveryEntry{request: r, key: fmt.Sprintf("staged/%x/%08d", sha256.Sum256([]byte("reject")), n)}
	}
	before := s.db.MaxVersion()
	_, handled, err := s.commitDiscoveryWindow(ctx, entries, "")
	require.NoError(t, err)
	require.False(t, handled)
	require.Equal(t, before, s.db.MaxVersion())
	counts, err := s.Counts()
	require.NoError(t, err)
	require.Zero(t, counts["admitted"])
	require.EqualValues(t, 2, counts["deferred_discoveries"])
	_, err = s.DrainDiscovery(ctx, 2)
	require.NoError(t, err)
	counts, err = s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["admitted"])
	require.EqualValues(t, 1, counts["budget_rejected"])
	require.Zero(t, counts["deferred_discoveries"])
}

func TestAtomicDiscoveryStaleCapacityPredictionFallsBack(t *testing.T) {
	ctx := context.Background()
	s := admissionStore(t, StoreParams{MaxPending: 8, MaxPendingPerOrigin: 1})
	require.NoError(t, s.Admit(ctx, admissionRequests(1, "same.test")[0]))
	requests := admissionRequests(2, "same.test")
	for n := range requests {
		requests[n].URI += "/new"
	}
	require.NoError(t, s.StageDiscovery(ctx, "stale", requests))
	entries := make([]discoveryEntry, len(requests))
	for n, r := range requests {
		entries[n] = discoveryEntry{capacityKnown: true, needsSlot: false, request: r, key: fmt.Sprintf("staged/%x/%08d", sha256.Sum256([]byte("stale")), n)}
	}
	before := s.db.MaxVersion()
	_, handled, err := s.commitDiscoveryWindow(ctx, entries, "")
	require.NoError(t, err)
	require.False(t, handled)
	require.Equal(t, before, s.db.MaxVersion())
	counts, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 1, counts["admitted"])
	require.EqualValues(t, 2, counts["deferred_discoveries"])
}
