package recovery

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestReplayMetadataAuditRejectsBodiesUnknownSchemasAndCancellation(t *testing.T) {
	path, _ := replayFixture(t)
	result, e := AuditReplayMetadata(context.Background(), path, "frontier", nil)
	require.NoError(t, e)
	require.True(t, result.Complete)
	require.Positive(t, result.Records)
	require.Positive(t, result.Namespaces["u"])
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, e = AuditReplayMetadata(ctx, path, "frontier", nil)
	require.ErrorIs(t, e, context.Canceled)
	require.False(t, result.Complete)
	_, e = AuditReplayMetadata(context.Background(), filepath.Join(t.TempDir(), "missing"), "frontier", nil)
	require.Error(t, e)
	for _, key := range []string{"meta/unexpected", "unknown/record"} {
		db, e := badger.Open(badger.DefaultOptions(path).WithLogger(nil))
		require.NoError(t, e)
		require.NoError(t, db.Update(func(tx *badger.Txn) error {
			return tx.Set([]byte(key), []byte(`{"features":{"ngram":["harmless synthetic fixture"]}}`))
		}))
		require.NoError(t, db.Close())
		result, e = AuditReplayMetadata(context.Background(), path, "frontier", nil)
		require.Error(t, e)
		require.False(t, result.Complete)
		db, e = badger.Open(badger.DefaultOptions(path).WithLogger(nil))
		require.NoError(t, e)
		require.NoError(t, db.Update(func(tx *badger.Txn) error { return tx.Delete([]byte(key)) }))
		require.NoError(t, db.Close())
	}
}

func TestReplayMetadataAuditCountsProtectionWithoutChangingSnapshot(t *testing.T) {
	path, policy := replayFixture(t)
	before, e := AuditReplayMetadata(context.Background(), path, "frontier", nil)
	require.NoError(t, e)
	checked, e := AuditReplayMetadata(context.Background(), path, "frontier", nil, policy)
	require.NoError(t, e)
	require.Equal(t, before.SHA256, checked.SHA256)
	require.Equal(t, before.Records, checked.Records)
	require.Equal(t, policy.Digest, checked.Policy)
	require.Positive(t, checked.BlockedRecords)
	require.Positive(t, checked.BlockedNamespaces["u"])
	require.Positive(t, checked.BlockedNamespaces["site_pending"])
	require.Equal(t, 2, checked.ProtectionKeySchema)
	_, e = AuditReplayMetadata(context.Background(), path, "frontier", nil, policy, policy)
	require.Error(t, e)
	policy.Digest = "invalid"
	_, e = AuditReplayMetadata(context.Background(), path, "frontier", nil, policy)
	require.Error(t, e)
}

func TestReplayKeyPolicyDistinguishesHostIndexesFromURLPaths(t *testing.T) {
	match := func(raw string) bool { return raw == "http://blocked.test" || raw == "http://blocked.test/" }
	require.True(t, replayKeyMatches("site_pending/blocked.test", match))
	require.True(t, replayKeyMatches("retry/00001/http://blocked.test/", match))
	require.False(t, replayKeyMatches("u/http://allowed.test/blocked.test/path", match))
}
