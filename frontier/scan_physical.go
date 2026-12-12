package frontier

import "github.com/dgraph-io/badger/v3"

// AllVersions makes Seek return tombstones instead of silently scanning an
// unbounded deleted range. Callers count each latest physical key against their
// pass budget, then skip its older versions without resurrecting deleted data.
func nextPhysicalKey(it *badger.Iterator, key string) {
	// Short MVCC chains are cheaper to step through than to seek from the LSM
	// root. Retain a strict bound before seeking past longer histories.
	for n := 0; n < 4; n++ {
		it.Next()
		if !it.Valid() || string(it.Item().Key()) != key {
			return
		}
	}
	it.Seek([]byte(key + "\x00"))
}
