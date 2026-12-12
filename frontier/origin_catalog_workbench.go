package frontier

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/dgraph-io/badger/v3"
)

// Candidate C caches directory entries, never accepted work or host credits.
// A transaction timestamp fences every cache hit against committed mutations.
type catalogWorkbench struct {
	sync.Mutex
	version   uint64
	prefix    string
	entries   []catalogChoice
	bytes     int
	complete  bool
	at, until int64
}

type catalogDirectory struct {
	tx        *badger.Txn
	prefix    []byte
	workbench *catalogWorkbench
	it        *badger.Iterator
	offset    int
	current   *catalogChoice
	overflow  bool
	ordered   bool
	root      uint64
	loaded    bool
	target    []byte
	now       int64
	delayed   int
}

func newCatalogDirectory(tx *badger.Txn, prefix []byte, cache *catalogWorkbench, legacy ...bool) *catalogDirectory {
	return newCatalogTimedDirectory(tx, prefix, cache, len(legacy) > 0 && legacy[0], math.MaxInt64)
}

func newCatalogTimedDirectory(tx *badger.Txn, prefix []byte, cache *catalogWorkbench, legacy bool, now int64) *catalogDirectory {
	d := &catalogDirectory{tx: tx, prefix: prefix, workbench: cache, ordered: !legacy, now: now}
	if cache != nil {
		cache.Lock()
		if cache.version != tx.ReadTs() || cache.prefix != string(prefix) || now < cache.at || cache.until > 0 && now >= cache.until {
			clear(cache.entries)
			cache.entries = cache.entries[:0]
			if cap(cache.entries) < 4096 {
				cache.entries = make([]catalogChoice, 0, 4096)
			}
			cache.version = tx.ReadTs()
			cache.prefix = string(prefix)
			cache.bytes = 4096 * 64
			cache.complete = false
			cache.at, cache.until = now, 0
		}
	}
	return d
}

func (d *catalogDirectory) cooling() int {
	if d.delayed == 0 && d.workbench != nil && d.workbench.complete && d.workbench.until > d.now {
		return 1
	}
	return d.delayed
}
func (d *catalogDirectory) close() {
	if d.it != nil {
		d.it.Close()
	}
	if d.workbench != nil {
		d.workbench.Unlock()
	}
}
func (d *catalogDirectory) next() {
	if d.current != nil {
		d.target = append(append([]byte{}, d.current.key...), 0)
	} else if cache := d.workbench; cache != nil && d.offset < len(cache.entries) {
		d.target = append(append([]byte{}, cache.entries[d.offset].key...), 0)
	}
	d.offset++
	d.current = nil
}

func (d *catalogDirectory) seekAfter(after string) {
	if after == "" {
		return
	}
	target := append([]byte(after), 0)
	d.target = target
	d.current = nil
	if cache := d.workbench; cache != nil {
		d.offset = sort.Search(len(cache.entries), func(n int) bool { return bytes.Compare(cache.entries[n].key, target) >= 0 })
		if d.offset < len(cache.entries) || cache.complete {
			return
		}
		// Seeking past an uncached prefix must not turn a partial suffix into
		// an apparently complete reusable directory.
		d.overflow = true
	}
	if d.ordered {
		return
	}
	opts := badger.DefaultIteratorOptions
	opts.Prefix = d.prefix
	opts.PrefetchValues = false
	d.it = d.tx.NewIterator(opts)
	d.it.Seek(target)
}

func (d *catalogDirectory) skipPastSite(site string) error {
	target := append(append(append([]byte{}, d.prefix...), []byte(site)...), 1)
	current, have, err := d.peek()
	if err != nil {
		return err
	}
	if !have || bytes.Compare(current.key, target) >= 0 {
		return nil
	}
	d.current = nil
	d.target = target
	if cache := d.workbench; cache != nil {
		d.offset = sort.Search(len(cache.entries), func(n int) bool { return bytes.Compare(cache.entries[n].key, target) >= 0 })
		if d.offset < len(cache.entries) || cache.complete {
			return nil
		}
		d.overflow = true
	}
	if d.ordered {
		return nil
	}
	if d.it == nil {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = d.prefix
		opts.PrefetchValues = false
		d.it = d.tx.NewIterator(opts)
	}
	d.it.Seek(target)
	return nil
}
func (d *catalogDirectory) peek() (catalogChoice, bool, error) {
	cache := d.workbench
	if cache != nil && d.offset < len(cache.entries) {
		return cache.entries[d.offset], true, nil
	}
	if d.current != nil {
		return *d.current, true, nil
	}
	if cache != nil && cache.complete {
		return catalogChoice{}, false, nil
	}
	var key []byte
	var id uint64
	if d.ordered {
		if !d.loaded {
			var err error
			d.root, err = orderRoot(d.tx, d.prefix)
			if err != nil {
				return catalogChoice{}, false, err
			}
			d.loaded = true
		}
		start := d.target
		if start == nil {
			start = d.prefix
		}
		var err error
		key, id, err = orderReadyLowerBound(d.tx, d.root, start, d.now, func(deadline int64) {
			d.delayed++
			if cache != nil && (cache.until == 0 || deadline < cache.until) {
				cache.until = deadline
			}
		})
		if err != nil {
			return catalogChoice{}, false, err
		}
		if id == 0 {
			if cache != nil && !d.overflow {
				cache.complete = true
			}
			return catalogChoice{}, false, nil
		}
	} else {
		if d.it == nil {
			opts := badger.DefaultIteratorOptions
			opts.Prefix = d.prefix
			opts.PrefetchValues = false
			d.it = d.tx.NewIterator(opts)
			start := d.target
			if start == nil {
				start = d.prefix
			}
			d.it.Seek(start)
		}
		if !d.it.ValidForPrefix(d.prefix) {
			if cache != nil && !d.overflow {
				cache.complete = true
			}
			return catalogChoice{}, false, nil
		}
		key = d.it.Item().KeyCopy(nil)
		raw, err := d.it.Item().ValueCopy(nil)
		if err != nil {
			return catalogChoice{}, false, err
		}
		if len(raw) != 8 {
			return catalogChoice{}, false, fmt.Errorf("invalid ready URL ID")
		}
		id = binary.BigEndian.Uint64(raw)
		d.it.Next()
	}
	if !bytes.HasPrefix(key, d.prefix) || len(key) < len(d.prefix)+8 {
		return catalogChoice{}, false, fmt.Errorf("invalid ready-origin key")
	}
	choice := catalogChoice{key: key, id: id, origin: binary.BigEndian.Uint64(key[len(key)-8:])}
	if cache != nil && !d.overflow && len(cache.entries) < 4096 && cache.bytes+len(key)+64 <= 64<<20 {
		cache.entries = append(cache.entries, choice)
		cache.bytes += len(key) + 64
	} else if cache != nil {
		d.overflow = true
	}
	d.current = &choice
	return choice, true, nil
}
