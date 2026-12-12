package originfrontier

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	radix "github.com/hashicorp/go-immutable-radix"
)

var repeatedBandDirectory = []byte("native/repeated-event-band/")
var repeatedModeDirectory = []byte("native/repeated-event-mode/")

// A derived directory belongs to the immutable committed shard view. It never
// acknowledges work. Overflow drops the directory and uses authoritative
// storage; partial catalogs cannot omit candidates or change classification.
type spineRepeatedLookup struct {
	records      *radix.Tree
	used, budget int64
}

func repeatedDirectoryKey(key []byte) bool {
	return bytes.HasPrefix(key, repeatedBandDirectory) || bytes.HasPrefix(key, repeatedModeDirectory) ||
		bytes.HasPrefix(key, []byte("family/")) && bytes.HasSuffix(key, []byte("/compact-match"))
}

func repeatedDirectoryCost(key, value []byte) int64 {
	return 256 + 2*int64(len(key)+len(value))
}

func (d *spineRepeatedLookup) set(key, value []byte) *spineRepeatedLookup {
	if d == nil || !bytes.HasPrefix(key, spineEvidencePrefix) {
		return d
	}
	key = key[len(spineEvidencePrefix):]
	if !repeatedDirectoryKey(key) {
		return d
	}
	next := *d
	if old, ok := next.records.Get(key); ok {
		next.used -= repeatedDirectoryCost(key, old.([]byte))
	}
	if value == nil {
		next.records, _, _ = next.records.Delete(key)
	} else {
		next.used += repeatedDirectoryCost(key, value)
		if next.used > next.budget {
			return nil
		}
		next.records, _, _ = next.records.Insert(bytes.Clone(key), bytes.Clone(value))
	}
	return &next
}

func loadSpineRepeatedLookup(db *pebble.DB, budget int64) (*spineRepeatedLookup, error) {
	d := &spineRepeatedLookup{records: radix.New(), budget: budget}
	for _, prefix := range [][]byte{repeatedModeDirectory, repeatedBandDirectory} {
		lower := spineEvidenceKey(prefix)
		upper := bytes.Clone(lower)
		upper[len(upper)-1]++
		it, err := db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
		if err != nil {
			return nil, err
		}
		for it.First(); it.Valid() && d != nil; it.Next() {
			d = d.set(it.Key(), it.Value())
			if d != nil && bytes.Equal(prefix, repeatedModeDirectory) {
				id := it.Key()[len(lower):]
				h := sha256.Sum256(append([]byte("repeated/family/"), id...))
				key := spineEvidenceKey([]byte("family/" + hex.EncodeToString(h[:]) + "/compact-match"))
				raw, closer, err := db.Get(key)
				if err == nil {
					d = d.set(key, raw)
					closer.Close()
				} else if !errors.Is(err, pebble.ErrNotFound) {
					it.Close()
					return nil, err
				}
			}
		}
		err = it.Error()
		it.Close()
		if err != nil || d == nil {
			return nil, err
		}
	}
	return d, nil
}
