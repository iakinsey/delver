package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestNativeOriginTrapFilledFrontierAdmitsUnrelatedWork(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), MaxPending: 512}
	s, err := OpenStore(params)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	for n := 0; n < 512; n++ {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("http://a-trap.test/%04d", n)}))
	}
	activateOriginFixture(t, s)
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		return write(tx, "trap/blocked/a-trap.test", TrapDecision{Site: "a-trap.test", Family: "synthetic"})
	}))
	require.NoError(t, s.StageDiscovery(ctx, "unrelated-durable-delivery", []message.FetcherRequest{{URI: "http://z-allowed.test/"}}))
	n, err := s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	require.Zero(t, n)
	page, err := s.ScanOriginPublicationCandidates(ctx, "host_diverse", "", ScanCursor{}, 512, 24, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Trapped, 128)
	require.NoError(t, s.ParkOriginTraps(ctx, page.Trapped))
	before, err := s.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 128, before["trap_parked"])
	require.NoError(t, s.ParkOriginTraps(ctx, page.Trapped))
	after, err := s.Counts()
	require.NoError(t, err)
	require.Equal(t, before, after, "parking replay must not change counters")
	require.NoError(t, s.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	n, err = s.DrainDiscovery(ctx, 128)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	page, err = s.ScanOriginPublicationCandidates(ctx, "host_diverse", "", ScanCursor{}, 512, 24, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Candidates, 1)
	require.Equal(t, "http://z-allowed.test/", page.Candidates[0].Request.URI)
	require.Len(t, primaryState(t, s), 513, "neither excluded nor unrelated work may be discarded")
	require.NoError(t, s.RestoreTrap(ctx, "a-trap.test"))
	require.NoError(t, s.DrainParked(ctx, 128))
	counts, err := s.Counts()
	require.NoError(t, err)
	require.LessOrEqual(t, counts["pending_and_active"], int64(512))
	require.Len(t, primaryState(t, s), 513)
	rows, err := s.Candidates(ctx, "host_diverse", "", 128)
	require.NoError(t, err)
	require.Len(t, rows, 2)
}
