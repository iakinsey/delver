package report

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
)

func TestLegacyRepeatedRestoreRequiresVerifiedURLCutoverAndRebases(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "report.sqlite")
	s, err := Open(path, false)
	require.NoError(t, err)
	defer func() { s.Close() }()
	_, err = s.ApplyRepeatedSource(ctx, "native/owner", 0, 1, []repetition.Update{sourceUpdate(1, "family", 3)})
	require.NoError(t, err)
	require.Error(t, s.RestoreLegacyRepeatedProjection(ctx, "restore", 100))
	digest := sha256.Sum256(nil)
	require.NoError(t, s.ActivateNativeURLAccounting(ctx, digest, 0, 0))
	require.NoError(t, s.BeginLegacyURLReceiptRestore(ctx, "restore"))
	require.Error(t, s.RestoreLegacyRepeatedProjection(ctx, "restore", 100))
	require.NoError(t, s.FinishLegacyURLReceiptRestore(ctx, "restore", digest, 0, 0))
	require.Error(t, s.RestoreLegacyRepeatedProjection(ctx, "restore", 0))
	require.Error(t, s.RepeatedPages([]repetition.Update{sourceUpdate(100, "too-soon", 5)}))
	for n := 0; n < 2; n++ {
		require.NoError(t, s.RestoreLegacyRepeatedProjection(ctx, "restore", 100))
	}
	require.Error(t, s.RestoreLegacyRepeatedProjection(ctx, "restore", 101))
	require.NoError(t, s.Close())
	s, err = Open(path, false)
	require.NoError(t, err)
	// Old legacy outbox rows are already covered by the retained native
	// projection. Fresh revisions must continue updating the same family.
	require.NoError(t, s.RepeatedPages([]repetition.Update{sourceUpdate(99, "family", 999)}))
	var payload string
	require.NoError(t, s.db.QueryRow(`SELECT payload FROM repeated_families WHERE id='family'`).Scan(&payload))
	require.Contains(t, payload, `"sites":3`)
	require.NoError(t, s.RepeatedPages([]repetition.Update{sourceUpdate(101, "family", 4)}))
	require.NoError(t, s.db.QueryRow(`SELECT payload FROM repeated_families WHERE id='family'`).Scan(&payload))
	require.Contains(t, payload, `"sites":4`)
}
