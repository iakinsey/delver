package frontier

import (
	"bytes"
	"math"

	"github.com/dgraph-io/badger/v3"
)

type catalogHeadDirectory interface {
	peek() (catalogChoice, bool, error)
	next()
	seekAfter(string)
	skipPastSite(string) error
	close()
	cooling() int
}

// Observe/off modes merge the existing normal and repeated streams by their
// traversal key. They must not impose priority merely because reclassification
// still has records to visit. The two iterators are bounded by the scan budget.
type catalogMergedDirectory struct {
	dirs     [2]*catalogDirectory
	class    byte
	selected int
}

func newCatalogMergedDirectory(tx *badger.Txn, class, kind byte, legacy ...bool) *catalogMergedDirectory {
	return newCatalogTimedMergedDirectory(tx, class, kind, len(legacy) > 0 && legacy[0], math.MaxInt64)
}

func newCatalogTimedMergedDirectory(tx *badger.Txn, class, kind byte, legacy bool, now int64) *catalogMergedDirectory {
	return &catalogMergedDirectory{dirs: [2]*catalogDirectory{newCatalogTimedDirectory(tx, catalogReadyPrefix(class, kind), nil, legacy, now), newCatalogTimedDirectory(tx, catalogReadyPrefix(class+1, kind), nil, legacy, now)}, class: class}
}

func (d *catalogMergedDirectory) cooling() int { return d.dirs[0].cooling() + d.dirs[1].cooling() }

func (d *catalogMergedDirectory) peek() (catalogChoice, bool, error) {
	var best catalogChoice
	have := false
	for n, dir := range d.dirs {
		c, ok, err := dir.peek()
		if err != nil {
			return c, false, err
		}
		if !ok {
			continue
		}
		c.key = bytes.Clone(c.key)
		c.key[len("mc/r/")] = d.class
		if !have || bytes.Compare(c.key, best.key) < 0 {
			best, have, d.selected = c, true, n
		}
	}
	return best, have, nil
}
func (d *catalogMergedDirectory) next() { d.dirs[d.selected].next() }
func (d *catalogMergedDirectory) seekAfter(after string) {
	for n, dir := range d.dirs {
		if len(after) < len("mc/r/")+2 {
			continue
		}
		key := []byte(after)
		key[len("mc/r/")] = d.class + byte(n)
		dir.seekAfter(string(key))
	}
}
func (d *catalogMergedDirectory) skipPastSite(site string) error {
	for _, dir := range d.dirs {
		if err := dir.skipPastSite(site); err != nil {
			return err
		}
	}
	return nil
}
func (d *catalogMergedDirectory) close() {
	for _, dir := range d.dirs {
		dir.close()
	}
}
