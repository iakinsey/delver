package frontier

import (
	"context"
	"math"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
)

func TestNativeProjectionRestorePreservesWatermarkAndFreshOutbox(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	s, err := OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, s.update(func(tx *badger.Txn) error { return write(tx, "repeated/revision", int64(75)) }))
	require.NoError(t, s.Close())
	source, err := OpenMigrationSource(params)
	require.NoError(t, err)
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	source.SetProtection(policy)
	require.NoError(t, source.store.update(func(tx *badger.Txn) error {
		return write(tx, "repeated/projection/00000000000000000075", repetition.Update{Revision: 75})
	}))
	_, err = source.RestoreNativeProjectionRevision(ctx, "job", 100)
	require.Error(t, err)
	_, scanned, done, err := source.ResetNativeLegacyProjection(ctx, "", 128)
	require.NoError(t, err)
	require.Equal(t, 1, scanned)
	require.True(t, done)
	for n := 0; n < 2; n++ {
		revision, e := source.RestoreNativeProjectionRevision(ctx, "job", 100)
		require.NoError(t, e)
		require.EqualValues(t, 100, revision)
	}
	_, err = source.RestoreNativeProjectionRevision(ctx, "job", 101)
	require.Error(t, err)
	_, err = source.RestoreNativeProjectionRevision(ctx, "overflow", math.MaxInt64)
	require.Error(t, err)
	require.NoError(t, source.Close())
	s, err = OpenStore(params)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.update(func(tx *badger.Txn) error {
		require.NoError(t, s.enqueueRepeatedProjection(tx, repetition.Update{}))
		var revision int64
		require.NoError(t, read(tx, "repeated/revision", &revision))
		require.EqualValues(t, 101, revision)
		var projected int64
		require.NoError(t, read(tx, "repeated/projected", &projected))
		require.EqualValues(t, 100, projected)
		var delta repetition.Update
		require.NoError(t, read(tx, "repeated/projection/00000000000000000101", &delta))
		require.EqualValues(t, 101, delta.Revision)
		return nil
	}))
}
