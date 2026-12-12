package frontier

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/trap"
	"github.com/stretchr/testify/require"
)

func trapLogicalState(t *testing.T, s *Store) map[string]string {
	t.Helper()
	state := map[string]string{}
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek([]byte("trap/")); it.ValidForPrefix([]byte("trap/")); it.Next() {
			key := string(it.Item().Key())
			raw, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			decoded, err := decodeStored(key, raw)
			if err != nil {
				return err
			}
			state[key] = string(decoded)
		}
		return nil
	}))
	return state
}

func TestCompactTrapFamilyPreservesHeldOutCorpus(t *testing.T) {
	ctx := context.Background()
	for variant := 0; variant < 20; variant++ {
		for rename := 0; rename < 3; rename++ {
			for _, malicious := range []bool{false, true} {
				t.Run(fmt.Sprintf("variant-%d/rename-%d/trap-%v", variant, rename, malicious), func(t *testing.T) {
					settings := trap.Default()
					stores := make([]*Store, 2)
					for n := range stores {
						s, err := OpenStore(StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), Traps: &settings})
						require.NoError(t, err)
						stores[n] = s
						t.Cleanup(func() { require.NoError(t, s.Close()) })
						s.clock = func() time.Time { return time.Unix(1000, 0) }
					}
					compact := stores[1]
					_, err := compact.PrepareOriginCatalog(ctx, 128)
					require.NoError(t, err)
					_, err = compact.VerifyOriginCatalog(ctx, 128)
					require.NoError(t, err)
					require.NoError(t, compact.ActivateOriginCatalog(ctx, func() error { return nil }))
					members := 3 + variant%5
					excluded := map[int]bool{}
					for page := 0; page < 20 && len(excluded) < members; page++ {
						for member := 0; member < members; member++ {
							if excluded[member] {
								continue
							}
							o := corpusObservation(t, 10000+variant*31+rename*137, variant, page, member, malicious)
							before, err := stores[0].ObserveTrap(ctx, o)
							require.NoError(t, err)
							after, err := compact.ObserveTrap(ctx, o)
							require.NoError(t, err)
							require.Equal(t, before, after, "page %d member %d", page, member)
							if before {
								excluded[member] = true
							}
						}
					}
					require.Equal(t, trapLogicalState(t, stores[0]), trapLogicalState(t, compact))
					before, err := stores[0].TrapDecisions(ctx)
					require.NoError(t, err)
					after, err := compact.TrapDecisions(ctx)
					require.NoError(t, err)
					require.Equal(t, before, after)
					if malicious {
						require.Len(t, excluded, members)
					} else {
						require.Empty(t, excluded)
					}
				})
			}
		}
	}
}

func TestCompactTrapFamilyPurgeAndInspection(t *testing.T) {
	ctx := context.Background()
	settings := trap.Default()
	settings.Automatic = false
	s, err := OpenStore(StoreParams{Path: t.TempDir(), Traps: &settings})
	require.NoError(t, err)
	defer s.Close()
	_, err = s.PrepareOriginCatalog(ctx, 128)
	require.NoError(t, err)
	_, err = s.VerifyOriginCatalog(ctx, 128)
	require.NoError(t, err)
	require.NoError(t, s.ActivateOriginCatalog(ctx, func() error { return nil }))
	for page := 0; page < 4; page++ {
		for member := 0; member < 3; member++ {
			o := corpusObservation(t, 1234, 0, page, member, false)
			_, err := s.ObserveTrap(ctx, o)
			require.NoError(t, err)
		}
	}
	compactCount := 0
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		it := tx.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek([]byte("trap/family/")); it.ValidForPrefix([]byte("trap/family/")); it.Next() {
			raw, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			require.True(t, compactTrapEncoding(raw))
			compactCount++
		}
		return nil
	}))
	require.Positive(t, compactCount)
	require.NoError(t, InspectMetadata(ctx, s.db, func(raw []byte) error { return nil }))
	target := corpusObservation(t, 1234, 0, 0, 0, false).Site
	match := func(raw string) bool { return strings.Contains(raw, target) }
	require.NoError(t, s.PurgeMatching(ctx, match))
	require.NoError(t, s.VerifyNoMatches(ctx, match))
	require.NoError(t, InspectMetadata(ctx, s.db, func(raw []byte) error { return nil }))
}
