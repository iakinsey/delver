package frontier

import (
	"context"
	"crypto/sha256"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestOfflineDetectorAuditUsesSharedLockAndDoesNotMutateSource(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "frontier")
	policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, e)
	defer policy.Close()
	_, e = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	owner, e := OpenStore(StoreParams{Path: path})
	require.NoError(t, e)
	require.NoError(t, owner.update(func(tx *badger.Txn) error {
		if e := write(tx, "repeated/source/00000000000000000001", repeatedPage{ID: 1, URI: "http://allowed.test/"}); e != nil {
			return e
		}
		if e := write(tx, "repeated/source/00000000000000000002", repeatedPage{ID: 2, URI: "http://blocked.test/"}); e != nil {
			return e
		}
		return write(tx, "body/not-a-detector", map[string]string{"text": "harmless synthetic excluded fixture"})
	}))
	_, e = AuditOfflineDetectors(ctx, path, policy.RecoveryPolicy())
	require.Error(t, e, "audit must not bypass active writer lock")
	require.NoError(t, owner.Close())
	hashes := func() map[string][32]byte {
		out := map[string][32]byte{}
		entries, e := os.ReadDir(path)
		require.NoError(t, e)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			raw, e := os.ReadFile(filepath.Join(path, entry.Name()))
			require.NoError(t, e)
			out[entry.Name()] = sha256.Sum256(raw)
		}
		return out
	}
	before := hashes()
	audit, e := AuditOfflineDetectors(ctx, path, policy.RecoveryPolicy())
	require.NoError(t, e)
	require.True(t, audit.ReadOnly)
	row := audit.Namespaces["repeated/source/"]
	require.EqualValues(t, 2, row.Records)
	require.EqualValues(t, 1, row.Blocked)
	require.Len(t, row.LogicalSHA256, 64)
	require.NotContains(t, audit.Namespaces, "body/")
	require.Equal(t, before, hashes())
}
