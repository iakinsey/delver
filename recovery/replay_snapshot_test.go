package recovery

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/resource/badgerstore"
	"github.com/stretchr/testify/require"
)

func TestReplaySnapshotRequiresClosedOwnerAndPreservesLogicalState(t *testing.T) {
	source, _ := replayFixture(t)
	target := filepath.Join(t.TempDir(), "snapshot")
	db, e := badger.Open(badger.DefaultOptions(source).WithLogger(nil))
	require.NoError(t, e)
	_, e = SnapshotReplayDatabase(context.Background(), source, target)
	require.Error(t, e)
	before, e := badgerstore.Digest(context.Background(), db)
	require.NoError(t, e)
	require.NoError(t, db.Close())
	proof, e := SnapshotReplayDatabase(context.Background(), source, target)
	require.NoError(t, e)
	require.Positive(t, proof.Files)
	require.Positive(t, proof.Bytes)
	require.NoError(t, VerifyReplaySnapshot(context.Background(), target, proof))
	fingerprint, e := VerifyReplaySnapshotFingerprint(context.Background(), target, proof)
	require.NoError(t, e)
	ordinary, e := FingerprintContext(context.Background(), target)
	require.NoError(t, e)
	require.Equal(t, ordinary, fingerprint)
	db, e = badger.Open(badger.DefaultOptions(target).WithLogger(nil).WithReadOnly(true))
	require.NoError(t, e)
	after, e := badgerstore.Digest(context.Background(), db)
	require.NoError(t, e)
	require.Equal(t, before, after)
	require.NoError(t, db.Close())
	// A same-size mutation must fail the independent reread, not just a count
	// or source/destination file-size comparison.
	f, e := os.OpenFile(filepath.Join(target, "MANIFEST"), os.O_WRONLY, 0)
	require.NoError(t, e)
	_, e = f.WriteAt([]byte{255}, 0)
	require.NoError(t, e)
	require.NoError(t, f.Close())
	require.Error(t, VerifyReplaySnapshot(context.Background(), target, proof))
	_, e = SnapshotReplayDatabase(context.Background(), source, target)
	require.Error(t, e)
}

func TestReplaySnapshotCancelledAndUnsafeInputsNeverPromote(t *testing.T) {
	source, _ := replayFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	target := filepath.Join(t.TempDir(), "cancelled")
	_, e := SnapshotReplayDatabase(ctx, source, target)
	require.ErrorIs(t, e, context.Canceled)
	_, e = os.Stat(target)
	require.True(t, os.IsNotExist(e))
	_, e = SnapshotReplayDatabase(context.Background(), source, filepath.Join(source, "inside"))
	require.Error(t, e)
	require.NoError(t, os.Symlink("MANIFEST", filepath.Join(source, "alias.sst")))
	_, e = SnapshotReplayDatabase(context.Background(), source, target)
	require.Error(t, e)
	_, e = os.Stat(target)
	require.True(t, os.IsNotExist(e))
}
