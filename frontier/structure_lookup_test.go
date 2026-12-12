package frontier

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/stretchr/testify/require"
)

func legacyStructureLookup(tx *badger.Txn, prefix string, signature []uint64) (map[string]bool, error) {
	out := map[string]bool{}
	if len(signature) != 64 {
		return out, nil
	}
	for band := 0; band < 16; band++ {
		p := fmt.Sprintf("%s%02d/%016x%016x%016x%016x/", prefix, band, signature[band*4], signature[band*4+1], signature[band*4+2], signature[band*4+3])
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		for it.Seek([]byte(p)); it.ValidForPrefix([]byte(p)) && len(out) < 64; it.Next() {
			out[strings.TrimPrefix(string(it.Item().Key()), p)] = true
		}
		it.Close()
	}
	return out, nil
}

func TestStructureLookupPrefixPreservesCandidateSet(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	base := make([]uint64, 64)
	for n := range base {
		base[n] = uint64(n + 1)
	}
	for _, prefix := range []string{"trap/band/", "repeated/band/"} {
		require.NoError(t, s.update(func(tx *badger.Txn) error {
			for n := 0; n < 96; n++ {
				signature := append([]uint64(nil), base...)
				if n%3 != 0 {
					signature[(n%15+1)*4] += uint64(n + 1)
				}
				if err := indexStructure(tx, prefix, fmt.Sprintf("family-%03d", n), signature); err != nil {
					return err
				}
			}
			return nil
		}))
		for _, signature := range [][]uint64{base, append([]uint64(nil), base[:63]...), make([]uint64, 64)} {
			require.NoError(t, s.view(func(tx *badger.Txn) error {
				before, err := legacyStructureLookup(tx, prefix, signature)
				if err != nil {
					return err
				}
				after, err := structureCandidates(tx, prefix, signature)
				require.Equal(t, before, after)
				return err
			}))
		}
	}
}
