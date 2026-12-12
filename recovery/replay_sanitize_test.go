package recovery

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/stretchr/testify/require"
)

func TestReplaySanitizePreservesEligibleWorkReceiptCountsAndOriginal(t *testing.T) {
	source, policy := replayFixture(t)
	params := frontier.StoreParams{Path: source, MaxPending: 100, MaxPendingPerOrigin: 100, Retention: frontier.DefaultRetention(), Reclamation: frontier.DefaultReclamation()}
	raw, e := json.Marshal(params)
	require.NoError(t, e)
	require.Error(t, SanitizeReplayDatabase(context.Background(), source, "frontier", raw, policy))
	target := filepath.Join(t.TempDir(), "isolated")
	proof, e := SnapshotReplayDatabase(context.Background(), source, target)
	require.NoError(t, e)
	require.NoError(t, VerifyReplaySnapshot(context.Background(), target, proof))
	require.NoError(t, SanitizeReplayDatabase(context.Background(), target, "frontier", raw, policy))
	params.Path = target
	s, e := frontier.OpenStore(params)
	require.NoError(t, e)
	counts, e := s.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 1, counts["pending_and_active"])
	require.EqualValues(t, 1, counts["deferred_discoveries"])
	n, e := s.DrainDiscovery(context.Background(), 128)
	require.NoError(t, e)
	require.Equal(t, 1, n)
	counts, e = s.Counts()
	require.NoError(t, e)
	require.EqualValues(t, 2, counts["pending_and_active"])
	require.Zero(t, counts["deferred_discoveries"])
	rows, _, e := s.Pending(context.Background(), "", 128)
	require.NoError(t, e)
	require.Len(t, rows, 2)
	for _, c := range rows {
		require.Empty(t, c.Request.Origin)
	}
	require.NoError(t, s.Close())
	// The isolated purge must not modify its original, including via shared
	// inodes or incorrectly reused source resource parameters.
	_, e = ExportFrontierReplay(context.Background(), source, &bytes.Buffer{}, policy)
	require.Error(t, e)
}
