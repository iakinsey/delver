package frontier

import (
	"fmt"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/trap"
)

// A group reuses only candidate IDs within one transaction. Family records are
// still read after every observation; indexing another family invalidates IDs.
// Nothing survives commit or retry, and no page content is cached.
type structureLookupKey struct {
	prefix    string
	signature [64]uint64
}
type structureLookupCache struct {
	values map[structureLookupKey]map[string]bool
}

func cachedStructureCandidates(tx *badger.Txn, prefix string, signature []uint64, caches ...*structureLookupCache) (map[string]bool, error) {
	if len(caches) == 0 || caches[0] == nil || len(signature) != 64 {
		return structureCandidates(tx, prefix, signature)
	}
	cache := caches[0]
	key := structureLookupKey{prefix: prefix}
	copy(key.signature[:], signature)
	if ids, ok := cache.values[key]; ok {
		return ids, nil // Callers treat candidate IDs as immutable.
	}
	ids, err := structureCandidates(tx, prefix, signature)
	if err == nil && len(cache.values) < 256 {
		if cache.values == nil {
			cache.values = make(map[structureLookupKey]map[string]bool)
		}
		cache.values[key] = ids
	}
	return ids, err
}

func invalidateStructureCandidates(prefix string, caches ...*structureLookupCache) {
	if len(caches) == 0 || caches[0] == nil {
		return
	}
	for key := range caches[0].values {
		if key.prefix == prefix {
			delete(caches[0].values, key)
		}
	}
}

// Both evidence policies use the same bounded structural lookup. Their
// observations, thresholds and decisions remain independent.
func structureCandidates(tx *badger.Txn, prefix string, signature []uint64) (map[string]bool, error) {
	out := map[string]bool{}
	if len(signature) != 64 {
		return out, nil
	}
	for _, key := range trap.BandPrefixes(prefix, signature) {
		if len(out) == 64 {
			break
		}
		p := string(key)
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = []byte(p)
		it := tx.NewIterator(opts)
		for it.Seek([]byte(p)); it.ValidForPrefix([]byte(p)) && len(out) < 64; it.Next() {
			out[strings.TrimPrefix(string(it.Item().Key()), p)] = true
		}
		it.Close()
	}
	return out, nil
}
func indexStructure(tx *badger.Txn, prefix, id string, signature []uint64) error {
	if len(signature) != 64 {
		return fmt.Errorf("structural signature must contain 64 values")
	}
	for _, key := range trap.BandPrefixes(prefix, signature) {
		k := string(key) + id
		if err := write(tx, k, true); err != nil {
			return err
		}
	}
	return nil
}
