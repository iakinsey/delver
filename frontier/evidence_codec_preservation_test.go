package frontier

import (
	"context"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func TestEvidenceUpdatesPreserveExistingCompactTrapEncoding(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	family := compactTrapFixture()
	key := "trap/family/" + family.ID
	raw, err := encodeCompactTrapFamily(family)
	require.NoError(t, err)
	require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Set([]byte(key), raw) }))
	// Metadata-only clones have no URL-catalog activation state. That must not
	// expand an already compact captured family back into decimal JSON.
	require.False(t, s.originCatalogSelected.Load())
	family.Observations = family.Observations[1:]
	require.NoError(t, s.update(func(tx *badger.Txn) error { return s.writeTrapFamily(tx, key, family) }))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		item, err := tx.Get([]byte(key))
		if err != nil {
			return err
		}
		if err = item.Value(func(raw []byte) error {
			require.True(t, compactTrapEncoding(raw), "expanded compact evidence on update")
			return nil
		}); err != nil {
			return err
		}
		var got TrapFamily
		err = read(tx, key, &got)
		require.Equal(t, family, got)
		return err
	}))
}

func TestEvidenceOwnerUsesCompactEncodingForNewTrapFamilies(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	s.EnableEvidenceOwner()
	family := compactTrapFixture()
	key := "trap/family/" + family.ID
	require.NoError(t, s.update(func(tx *badger.Txn) error { return s.writeTrapFamily(tx, key, family) }))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		item, err := tx.Get([]byte(key))
		if err != nil {
			return err
		}
		return item.Value(func(raw []byte) error {
			require.True(t, compactTrapEncoding(raw), "new evidence family used legacy decimal encoding")
			return nil
		})
	}))
}

func TestCompactTrapEncodingSurvivesProtectionCleanup(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	family := compactTrapFixture()
	key := "trap/family/" + family.ID
	raw, err := encodeCompactTrapFamily(family)
	require.NoError(t, err)
	require.NoError(t, s.update(func(tx *badger.Txn) error { return tx.Set([]byte(key), raw) }))
	match := func(raw string) bool { return strings.Contains(raw, "member-0.test") }
	require.NoError(t, s.PurgeMatching(context.Background(), match))
	require.NoError(t, s.VerifyNoMatches(context.Background(), match))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		item, err := tx.Get([]byte(key))
		if err != nil {
			return err
		}
		if err = item.Value(func(raw []byte) error {
			require.True(t, compactTrapEncoding(raw), "cleanup expanded packed evidence")
			return nil
		}); err != nil {
			return err
		}
		var got TrapFamily
		err = read(tx, key, &got)
		require.Len(t, got.Observations, 99)
		require.Nil(t, got.URLs)
		return err
	}))
}
