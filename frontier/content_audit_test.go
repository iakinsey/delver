package frontier

import (
	"context"
	"encoding/json"
	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestMetadataAuditCoversSchedulingClassesAndRejectsUnknownNamespaces(t *testing.T) {
	store, e := OpenStore(StoreParams{Path: t.TempDir(), CacheBudgetMB: 32})
	require.NoError(t, e)
	defer store.Close()
	db := store.db
	require.NoError(t, db.Update(func(tx *badger.Txn) error {
		for _, repeated := range []bool{false, true} {
			for _, attempt := range []int{0, 1} {
				c := Candidate{Repeated: repeated}
				c.Request.Attempt = attempt
				c.Request.URI = "http://fixture.test/"
				if e := schedule(tx, c, false); e != nil {
					return e
				}
			}
		}
		return tx.Set([]byte("hash/fixture"), nil)
	}))
	count := 0
	require.NoError(t, InspectMetadata(context.Background(), db, func(raw []byte) error { count++; require.True(t, json.Valid(raw)); return nil }))
	require.GreaterOrEqual(t, count, 13)
	require.NoError(t, db.Update(func(tx *badger.Txn) error { return tx.Set([]byte("unsupported/fixture"), []byte(`{}`)) }))
	require.Error(t, InspectMetadata(context.Background(), db, func([]byte) error { return nil }))
}
