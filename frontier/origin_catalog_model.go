package frontier

// Internal numeric-ID catalog. Legacy state remains authoritative while its
// shadow projection is built. The owning migration activates selection and
// retires duplicate payloads only after verification.

import (
	"bytes"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

type catalogOrigin struct {
	ID           uint64
	Origin, Site string
	ReadyAt      int64
	Pending      [4]uint64
}

func catalogOriginPending(origin catalogOrigin) bool {
	for _, n := range origin.Pending {
		if n > 0 {
			return true
		}
	}
	return false
}

type originCatalogModel struct {
	db            *badger.DB
	view          func(func(*badger.Txn) error) error
	compactOnly   bool
	mergeRepeated bool
	policy        *protection.Policy
	hash          func([]byte) [32]byte
	workbench     *catalogWorkbench
	filter        func(*badger.Txn, Candidate) (bool, bool, error)
	skipSite      func(string) bool
	legacyCeiling uint64
}

func catalogNumber(n uint64) []byte {
	var out [8]byte
	binary.BigEndian.PutUint64(out[:], n)
	return out[:]
}
func catalogID(prefix string, id uint64) []byte { return append([]byte(prefix), catalogNumber(id)...) }
func catalogClass(c Candidate) byte {
	var class byte
	if c.Repeated {
		class++
	}
	if c.Request.Attempt > 0 {
		class += 2
	}
	return class
}
func catalogOrdering(strategy byte, c Candidate) []byte {
	depth, sequence := uint64(c.Request.Depth), uint64(c.Sequence)
	if strategy == 'd' {
		depth = uint64(2147483647) - depth
		sequence = uint64(9223372036854775807) - sequence
	}
	if strategy == 't' {
		return catalogNumber(uint64(c.Sequence))
	}
	return append(catalogNumber(depth), catalogNumber(sequence)...)
}
func catalogStrategies(class byte) []byte {
	if class >= 2 {
		return []byte{'t'}
	}
	return []byte{'b', 'd', 'h'}
}
func catalogQueuePrefix(origin uint64, class, strategy byte) []byte {
	return append(catalogID("mc/q/", origin), class, strategy)
}
func catalogReadyPrefix(class, strategy byte) []byte { return append([]byte("mc/r/"), class, strategy) }
func catalogReadyKey(origin catalogOrigin, class, strategy byte, c Candidate) []byte {
	key := catalogReadyPrefix(class, strategy)
	if strategy == 'h' {
		key = append(key, []byte(origin.Site)...)
		key = append(key, 0)
	}
	key = append(key, catalogOrdering(strategy, c)...)
	return append(key, catalogNumber(origin.ID)...)
}

func catalogSetReady(tx *badger.Txn, key, value []byte, readiness ...int64) error {
	if !validCatalogReadyKey(key) || len(value) != 8 {
		return fmt.Errorf("invalid ready-origin reference")
	}
	if err := orderSet(tx, key[:len("mc/r/")+2], key, binary.BigEndian.Uint64(value), readiness...); err != nil {
		return err
	}
	return tx.Set(key, value)
}

func catalogRemoveReady(tx *badger.Txn, key []byte) error {
	if !validCatalogReadyKey(key) {
		return fmt.Errorf("invalid ready-origin reference")
	}
	if err := orderRemove(tx, key[:len("mc/r/")+2], key); err != nil {
		return err
	}
	return tx.Delete(key)
}
func catalogRead(tx *badger.Txn, key []byte, value interface{}) error {
	item, e := tx.Get(key)
	if e != nil {
		return e
	}
	return item.Value(func(raw []byte) error { return json.Unmarshal(raw, value) })
}
func catalogWrite(tx *badger.Txn, key []byte, value interface{}) error {
	raw, e := json.Marshal(value)
	if e != nil {
		return e
	}
	return tx.Set(key, raw)
}
func (m *originCatalogModel) origin(tx *badger.Txn, uri string) (catalogOrigin, error) {
	u, e := url.Parse(uri)
	if e != nil {
		return catalogOrigin{}, e
	}
	name := u.Scheme + "://" + u.Host
	key := []byte("mc/origin/" + name)
	var origin catalogOrigin
	if e = catalogRead(tx, key, &origin); e == nil {
		return origin, nil
	} else if e != badger.ErrKeyNotFound {
		return origin, e
	}
	var sequence uint64
	if e = catalogRead(tx, []byte("mc/origin-sequence"), &sequence); e != nil && e != badger.ErrKeyNotFound {
		return origin, e
	}
	if sequence == ^uint64(0) {
		return origin, fmt.Errorf("origin ID space exhausted")
	}
	sequence++
	origin = catalogOrigin{ID: sequence, Origin: name, Site: site.Key(uri)}
	if err := catalogRead(tx, []byte("cool/"+u.Host), &origin.ReadyAt); err != nil && err != badger.ErrKeyNotFound {
		return origin, err
	}
	if e = catalogWrite(tx, []byte("mc/origin-sequence"), sequence); e != nil {
		return origin, e
	}
	if e = catalogWrite(tx, catalogID("mc/origin-id/", origin.ID), origin); e != nil {
		return origin, e
	}
	return origin, catalogWrite(tx, key, origin)
}

// exactID verifies the original URL for every hash-bucket hit. Deliberate hash
// collisions in tests cannot discard a different URL.
func (m *originCatalogModel) exactID(tx *badger.Txn, uri string) (uint64, error) {
	id, _, err := m.lookupCandidate(tx, uri)
	return id, err
}

func (m *originCatalogModel) lookupCandidate(tx *badger.Txn, uri string) (uint64, Candidate, error) {
	hash := m.hash
	if hash == nil {
		hash = sha256.Sum256
	}
	sum := hash([]byte(uri))
	// A point-read conflict key protects an empty hash bucket from phantom
	// insertions by concurrent transactions. Iterator range reads alone do not.
	if item, e := tx.Get(append([]byte("mc/hash-fence/"), sum[:]...)); e == nil {
		raw, err := item.ValueCopy(nil)
		if err != nil {
			return 0, Candidate{}, err
		}
		// The conflict key also carries a verified common-case bucket head.
		// Older one-byte fences and collisions use the exact bucket below.
		if len(raw) == 8 {
			id := binary.BigEndian.Uint64(raw)
			var c Candidate
			if err := catalogRead(tx, catalogID("mc/url/", id), &c); err != nil {
				return 0, Candidate{}, err
			}
			if c.Request.URI == uri {
				return id, c, nil
			}
		}
	} else if e == badger.ErrKeyNotFound {
		// The codec maintains a fence for every nonempty hash bucket,
		// including after deleting one member of a colliding bucket.
		return 0, Candidate{}, badger.ErrKeyNotFound
	} else {
		return 0, Candidate{}, e
	}
	prefix := append([]byte("mc/hash/"), sum[:]...)
	opts := badger.DefaultIteratorOptions
	opts.Prefix = prefix
	opts.PrefetchValues = false
	it := tx.NewIterator(opts)
	defer it.Close()
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		key := it.Item().Key()
		if len(key) != len(prefix)+8 {
			return 0, Candidate{}, fmt.Errorf("invalid catalog lookup")
		}
		id := binary.BigEndian.Uint64(key[len(prefix):])
		var c Candidate
		if e := catalogRead(tx, catalogID("mc/url/", id), &c); e != nil {
			return 0, Candidate{}, e
		}
		if c.Request.URI == uri {
			return id, c, nil
		}
	}
	return 0, Candidate{}, badger.ErrKeyNotFound
}

// URL identity and traversal sequence have different lifetimes. Staging can
// allocate an ID before admission; doing so must not change BFS/DFS order.
func (m *originCatalogModel) intern(tx *badger.Txn, uri string, preferred ...uint64) (uint64, error) {
	canonical, e := Normalize(uri, "")
	if e != nil {
		return 0, e
	}
	if canonical != uri {
		return 0, fmt.Errorf("noncanonical catalog URL")
	}
	if e = m.policy.Check(uri); e != nil {
		return 0, e
	}
	if id, e := m.exactID(tx, uri); e == nil {
		return id, nil
	} else if e != badger.ErrKeyNotFound {
		return 0, e
	}
	var sequence uint64
	if e = catalogRead(tx, []byte("mc/url-sequence"), &sequence); e != nil && e != badger.ErrKeyNotFound {
		return 0, e
	}
	chosen := uint64(0)
	if len(preferred) > 0 && preferred[0] > 0 && preferred[0] <= m.legacyCeiling {
		chosen = preferred[0]
		if _, err := tx.Get(catalogID("mc/url/", chosen)); err == nil {
			return 0, fmt.Errorf("duplicate legacy URL sequence or missing exact lookup")
		} else if err != badger.ErrKeyNotFound {
			return 0, err
		}
	} else {
		if sequence == ^uint64(0) {
			return 0, fmt.Errorf("URL ID space exhausted")
		}
		sequence++
		chosen = sequence
	}
	if chosen > sequence {
		sequence = chosen
	}
	if e = catalogWrite(tx, []byte("mc/url-sequence"), sequence); e != nil {
		return 0, e
	}
	c := Candidate{State: "unadmitted"}
	c.Request.URI = uri
	if e = catalogWrite(tx, catalogID("mc/url/", chosen), c); e != nil {
		return 0, e
	}
	hash := m.hash
	if hash == nil {
		hash = sha256.Sum256
	}
	sum := hash([]byte(uri))
	if e = tx.Set(append([]byte("mc/hash-fence/"), sum[:]...), catalogNumber(chosen)); e != nil {
		return 0, e
	}
	if e = tx.Set(append(append([]byte("mc/hash/"), sum[:]...), catalogNumber(chosen)...), nil); e != nil {
		return 0, e
	}
	return chosen, nil
}

func catalogPending(c Candidate) bool { return c.Terminal == 0 && c.State == "pending" }

// remove deletes the exact URL identity and its scheduling references together.
// Shared hash buckets retain other URLs, including deliberate hash collisions.
func (m *originCatalogModel) remove(tx *badger.Txn, uri string, now int64) error {
	id, err := m.exactID(tx, uri)
	if err == badger.ErrKeyNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	var c Candidate
	if err := catalogRead(tx, catalogID("mc/url/", id), &c); err != nil {
		return err
	}
	if c.State == "reserved" {
		if err := catalogRemoveReserved(tx, c, id); err != nil {
			return err
		}
	}
	if catalogPending(c) {
		c.State, c.Terminal = "excluded", now
		if err := m.put(tx, c, now); err != nil {
			return err
		}
	}
	hash := m.hash
	if hash == nil {
		hash = sha256.Sum256
	}
	sum := hash([]byte(uri))
	if err := tx.Delete(append(append([]byte("mc/hash/"), sum[:]...), catalogNumber(id)...)); err != nil {
		return err
	}
	fence := append([]byte("mc/hash-fence/"), sum[:]...)
	prefix := append([]byte("mc/hash/"), sum[:]...)
	opts := badger.DefaultIteratorOptions
	opts.Prefix, opts.PrefetchValues = prefix, false
	it := tx.NewIterator(opts)
	it.Seek(prefix)
	var remaining []byte
	if it.ValidForPrefix(prefix) {
		key := it.Item().Key()
		if len(key) != len(prefix)+8 {
			it.Close()
			return fmt.Errorf("invalid catalog lookup")
		}
		remaining = append([]byte(nil), key[len(prefix):]...)
	}
	it.Close()
	if len(remaining) == 0 {
		if err := tx.Delete(fence); err != nil {
			return err
		}
	} else if err := tx.Set(fence, remaining); err != nil {
		return err
	}
	return tx.Delete(catalogID("mc/url/", id))
}

type catalogHeadScope struct {
	origin uint64
	class  byte
}

func (m *originCatalogModel) putBatch(tx *badger.Txn, rows []Candidate, now int64) error {
	if len(rows) > 128 {
		return fmt.Errorf("catalog batch exceeds 128 records")
	}
	dirty := map[catalogHeadScope]catalogOrigin{}
	for _, c := range rows {
		if e := m.put(tx, c, now, dirty); e != nil {
			return e
		}
	}
	keys := make([]catalogHeadScope, 0, len(dirty))
	for key := range dirty {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].origin != keys[j].origin {
			return keys[i].origin < keys[j].origin
		}
		return keys[i].class < keys[j].class
	})
	for _, key := range keys {
		if e := m.rehead(tx, dirty[key], key.class, now); e != nil {
			return e
		}
	}
	return nil
}

func (m *originCatalogModel) put(tx *badger.Txn, c Candidate, now int64, dirty ...map[catalogHeadScope]catalogOrigin) error {
	if c.Sequence <= 0 || c.Request.Depth < 0 {
		return fmt.Errorf("invalid catalog identity")
	}
	if e := m.policy.Check(c.Request.URI); e != nil {
		return e
	}
	id, e := m.intern(tx, c.Request.URI, uint64(c.Sequence))
	if e != nil {
		return e
	}
	var old Candidate
	if e = catalogRead(tx, catalogID("mc/url/", id), &old); e != nil {
		return e
	}
	if old.Sequence > 0 && old.Sequence != c.Sequence && old.Terminal == 0 {
		return fmt.Errorf("traversal sequence changed for active URL")
	}
	if err := catalogMirrorReserved(tx, old, c, id); err != nil {
		return err
	}
	if !catalogPending(old) && !catalogPending(c) {
		return catalogWrite(tx, catalogID("mc/url/", id), c)
	}
	// Provenance and analysis metadata do not change traversal order. Replacing
	// the same pending key used to delete/reinsert every strategy's radix path
	// and rebuild heads, amplifying one payload update into many index writes.
	if catalogPending(old) && catalogPending(c) && catalogClass(old) == catalogClass(c) && old.Sequence == c.Sequence && old.Request.Depth == c.Request.Depth {
		return catalogWrite(tx, catalogID("mc/url/", id), c)
	}
	origin, e := m.origin(tx, c.Request.URI)
	if e != nil {
		return e
	}
	// Counts belong to the same transaction as pending references and heads.
	// An empty origin/class can then advance without creating an iterator over
	// the transaction's growing write set.
	if catalogPending(old) != catalogPending(c) || catalogClass(old) != catalogClass(c) {
		if catalogPending(old) {
			class := catalogClass(old)
			if origin.Pending[class] == 0 {
				return fmt.Errorf("origin pending count underflow")
			}
			origin.Pending[class]--
		}
		if catalogPending(c) {
			class := catalogClass(c)
			if origin.Pending[class] == ^uint64(0) {
				return fmt.Errorf("origin pending count overflow")
			}
			origin.Pending[class]++
		}
		if e := catalogWrite(tx, []byte("mc/origin/"+origin.Origin), origin); e != nil {
			return e
		}
		if e := catalogWrite(tx, catalogID("mc/origin-id/", origin.ID), origin); e != nil {
			return e
		}
		if origin.ReadyAt > 0 {
			key := append(catalogID("mc/delay/", uint64(origin.ReadyAt)), catalogNumber(origin.ID)...)
			if catalogOriginPending(origin) {
				if e := catalogWrite(tx, key, origin); e != nil {
					return e
				}
			} else if e := tx.Delete(key); e != nil {
				return e
			}
		}
	}
	if catalogPending(old) {
		if e = m.pending(tx, origin, old, true, id); e != nil {
			return e
		}
	}
	if e = catalogWrite(tx, catalogID("mc/url/", id), c); e != nil {
		return e
	}
	if catalogPending(c) {
		if e = m.pending(tx, origin, c, false, id); e != nil {
			return e
		}
	}
	if m.compactOnly {
		return nil
	}
	classes := []byte{catalogClass(c)}
	if catalogClass(old) != catalogClass(c) {
		classes = append(classes, catalogClass(old))
	}
	for _, class := range classes {
		if len(dirty) > 0 {
			dirty[0][catalogHeadScope{origin.ID, class}] = origin
			continue
		}
		if e = m.updateHead(tx, origin, class, old, c, id, now); e != nil {
			return e
		}
	}
	return nil
}

// updateHead uses the durable head as an insertion/deletion hint. Only removing
// the current best record requires seeking its successor. In particular, a new
// origin must not build three transaction iterators just to publish its first
// pending record. All comparisons use the same keys as the authoritative index.
func (m *originCatalogModel) updateHead(tx *badger.Txn, origin catalogOrigin, class byte, old, next Candidate, id uint64, now int64) error {
	for _, strategy := range catalogStrategies(class) {
		head := append(catalogID("mc/head/", origin.ID), class, strategy)
		var previous []byte
		if item, err := tx.Get(head); err == nil {
			var err error
			previous, err = item.ValueCopy(nil)
			if err != nil {
				return err
			}
		} else if err != badger.ErrKeyNotFound {
			return err
		}
		removed := catalogPending(old) && catalogClass(old) == class && bytes.Equal(previous, catalogReadyKey(origin, class, strategy, old))
		inserted := catalogPending(next) && catalogClass(next) == class
		if removed {
			// The successor may already have existed before this mutation.
			// Rebuild the class once, including all strategy heads, then stop.
			return m.rehead(tx, origin, class, now)
		}
		if !inserted {
			continue
		}
		ready := catalogReadyKey(origin, class, strategy, next)
		if len(previous) != 0 && bytes.Compare(previous, ready) <= 0 {
			continue
		}
		if len(previous) != 0 {
			if err := catalogRemoveReady(tx, previous); err != nil {
				return err
			}
		}
		if err := catalogSetReady(tx, ready, catalogNumber(id), origin.ReadyAt); err != nil {
			return err
		}
		if err := tx.Set(head, ready); err != nil {
			return err
		}
	}
	return nil
}

func (m *originCatalogModel) pending(tx *badger.Txn, origin catalogOrigin, c Candidate, remove bool, id uint64) error {
	class := catalogClass(c)
	for _, strategy := range catalogStrategies(class) {
		key := append(catalogQueuePrefix(origin.ID, class, strategy), catalogOrdering(strategy, c)...)
		if m.compactOnly {
			key = catalogReadyKey(origin, class, strategy, c)
		}
		var e error
		if remove {
			if !m.compactOnly {
				if e := orderRemove(tx, catalogQueuePrefix(origin.ID, class, strategy), key); e != nil {
					return e
				}
			}
			e = tx.Delete(key)
		} else {
			if item, err := tx.Get(key); err == nil {
				previous, err := item.ValueCopy(nil)
				if err != nil {
					return err
				}
				if !bytes.Equal(previous, catalogNumber(id)) {
					return fmt.Errorf("duplicate origin traversal ordering identity")
				}
			} else if err != badger.ErrKeyNotFound {
				return err
			}
			if !m.compactOnly {
				if e := orderSet(tx, catalogQueuePrefix(origin.ID, class, strategy), key, id); e != nil {
					return e
				}
			}
			e = tx.Set(key, catalogNumber(id))
		}
		if e != nil {
			return e
		}
	}
	return nil
}

func (m *originCatalogModel) rehead(tx *badger.Txn, origin catalogOrigin, class byte, now int64) error {
	for _, strategy := range catalogStrategies(class) {
		head := append(catalogID("mc/head/", origin.ID), class, strategy)
		if item, e := tx.Get(head); e == nil {
			previous, e := item.ValueCopy(nil)
			if e != nil {
				return e
			}
			if e = catalogRemoveReady(tx, previous); e != nil {
				return e
			}
			if e = tx.Delete(head); e != nil {
				return e
			}
		} else if e != badger.ErrKeyNotFound {
			return e
		}
		if origin.Pending[class] == 0 {
			continue
		}
		prefix := catalogQueuePrefix(origin.ID, class, strategy)
		root, e := orderRoot(tx, prefix)
		if e != nil {
			return e
		}
		_, id, e := orderLowerBound(tx, root, prefix)
		if e != nil {
			return e
		}
		if id == 0 {
			return fmt.Errorf("origin pending count has no ordered head")
		}
		raw := catalogNumber(id)
		var c Candidate
		if e = catalogRead(tx, catalogID("mc/url/", binary.BigEndian.Uint64(raw)), &c); e != nil {
			return e
		}
		ready := catalogReadyKey(origin, class, strategy, c)
		if e = catalogSetReady(tx, ready, raw, origin.ReadyAt); e != nil {
			return e
		}
		if e = tx.Set(head, ready); e != nil {
			return e
		}
	}
	return nil
}

func (m *originCatalogModel) cool(tx *badger.Txn, uri string, until, now int64) error {
	origin, e := m.origin(tx, uri)
	if e != nil {
		return e
	}
	if origin.ReadyAt == until {
		return nil
	}
	if origin.ReadyAt > 0 {
		if e = tx.Delete(append(catalogID("mc/delay/", uint64(origin.ReadyAt)), catalogNumber(origin.ID)...)); e != nil {
			return e
		}
	}
	origin.ReadyAt = until
	if e = catalogWrite(tx, []byte("mc/origin/"+origin.Origin), origin); e != nil {
		return e
	}
	if e = catalogWrite(tx, catalogID("mc/origin-id/", origin.ID), origin); e != nil {
		return e
	}
	if until > now && catalogOriginPending(origin) {
		if e = catalogWrite(tx, append(catalogID("mc/delay/", uint64(until)), catalogNumber(origin.ID)...), origin); e != nil {
			return e
		}
	}
	if !m.compactOnly {
		for class := byte(0); class < 4; class++ {
			for _, strategy := range catalogStrategies(class) {
				head := append(catalogID("mc/head/", origin.ID), class, strategy)
				item, err := tx.Get(head)
				if err == badger.ErrKeyNotFound {
					continue
				}
				if err != nil {
					return err
				}
				key, err := item.ValueCopy(nil)
				if err != nil {
					return err
				}
				item, err = tx.Get(key)
				if err != nil {
					return err
				}
				value, err := item.ValueCopy(nil)
				if err != nil || len(value) != 8 {
					return fmt.Errorf("invalid cooling origin head")
				}
				if err := orderSet(tx, catalogReadyPrefix(class, strategy), key, binary.BigEndian.Uint64(value), until); err != nil {
					return err
				}
			}
		}
	}
	// Ordered heads remain indexed while cooling. Selection checks the
	// committed origin timestamp before decoding a candidate, so expiry does
	// not need a writer transaction or a fresh fsync on the selection path.
	return nil
}

func (m *originCatalogModel) releaseDue(tx *badger.Txn, now int64, limit int) (int, error) {
	opts := badger.DefaultIteratorOptions
	opts.Prefix = []byte("mc/delay/")
	opts.PrefetchValues = false
	it := tx.NewIterator(opts)
	defer it.Close()
	count := 0
	for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix) && count < limit; it.Next() {
		key := it.Item().KeyCopy(nil)
		if len(key) != len(opts.Prefix)+16 {
			return count, fmt.Errorf("invalid delayed origin")
		}
		if binary.BigEndian.Uint64(key[len(opts.Prefix):]) > uint64(now) {
			break
		}
		var origin catalogOrigin
		if e := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &origin) }); e != nil {
			return count, e
		}
		if e := m.cool(tx, origin.Origin, 0, now); e != nil {
			return count, e
		}
		count++
	}
	return count, nil
}

type catalogChoice struct {
	key        []byte
	id, origin uint64
}
type catalogChoices []catalogChoice

type catalogScanPosition struct {
	After              string
	EndBefore          string
	Complete           bool
	HostDeferred       int
	ProtectionDeferred int
	Cooling            int
}

func (h catalogChoices) Len() int            { return len(h) }
func (h catalogChoices) Less(i, j int) bool  { return bytes.Compare(h[i].key, h[j].key) < 0 }
func (h catalogChoices) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *catalogChoices) Push(v interface{}) { *h = append(*h, v.(catalogChoice)) }
func (h *catalogChoices) Pop() interface{}   { n := len(*h) - 1; v := (*h)[n]; *h = (*h)[:n]; return v }

func (m *originCatalogModel) candidates(ctx context.Context, strategy string, class byte, now int64, limit, scanLimit int, ready func(string) bool) ([]Candidate, int, error) {
	return m.window(ctx, strategy, class, now, limit, scanLimit, func(origin string) int {
		if ready != nil && !ready(origin) {
			return 0
		}
		if strategy == "host_diverse" || strategy == "adaptive" {
			return 1
		}
		return limit
	})
}

// window lazily merges origin heads with successors from already selected
// origins. Thus BFS/DFS do not silently become one-URL-per-origin strategies.
func (m *originCatalogModel) window(ctx context.Context, strategy string, class byte, now int64, limit, scanLimit int, credits func(string) int, positions ...*catalogScanPosition) ([]Candidate, int, error) {
	kind := byte('b')
	if strategy == "host_diverse" || strategy == "adaptive" {
		kind = 'h'
	} else if strategy == "depth_first" {
		kind = 'd'
	}
	if class >= 2 {
		kind = 't'
	}
	prefix := catalogReadyPrefix(class, kind)
	rows := make([]Candidate, 0, limit)
	inspected := 0
	seen := map[string]bool{}
	origins := map[uint64]catalogOrigin{}
	quota := map[uint64]int{}
	used := map[uint64]int{}
	err := m.readView(func(tx *badger.Txn) error {
		var directory catalogHeadDirectory
		if m.mergeRepeated {
			directory = newCatalogTimedMergedDirectory(tx, class, kind, m.compactOnly, now)
		} else {
			directory = newCatalogTimedDirectory(tx, prefix, m.workbench, m.compactOnly, now)
		}
		defer directory.close()
		position := &catalogScanPosition{}
		if len(positions) > 0 {
			position = positions[0]
			directory.seekAfter(position.After)
			position.Complete = false
			position.HostDeferred = 0
			position.ProtectionDeferred = 0
		}
		position.Cooling = 0
		defer func() { position.Cooling += directory.cooling() }()
		pending := &catalogChoices{}
		heap.Init(pending)
		successor := func(origin catalogOrigin, c Candidate) error {
			if m.compactOnly {
				return nil
			}
			queueClass := class
			if m.mergeRepeated {
				queueClass = catalogClass(c)
			}
			qp := catalogQueuePrefix(origin.ID, queueClass, kind)
			start := append(append(append([]byte{}, qp...), catalogOrdering(kind, c)...), 0)
			root, e := orderRoot(tx, qp)
			if e != nil {
				return e
			}
			queuedKey, id, e := orderLowerBound(tx, root, start)
			if e != nil {
				return e
			}
			if id == 0 {
				return nil
			}
			key := append([]byte{}, prefix...)
			if kind == 'h' {
				key = append(key, []byte(origin.Site)...)
				key = append(key, 0)
			}
			key = append(key, queuedKey[len(qp):]...)
			key = append(key, catalogNumber(origin.ID)...)
			heap.Push(pending, catalogChoice{key: key, id: id, origin: origin.ID})
			return nil
		}
		for len(rows) < limit && inspected < scanLimit {
			if e := ctx.Err(); e != nil {
				return e
			}
			global, have, e := directory.peek()
			if e != nil {
				return e
			}
			if !have && pending.Len() == 0 {
				break
			}
			var choice catalogChoice
			if pending.Len() > 0 && (!have || bytes.Compare((*pending)[0].key, global.key) < 0) {
				choice = heap.Pop(pending).(catalogChoice)
			} else {
				choice = global
				directory.next()
			}
			if position.EndBefore != "" && bytes.Compare(choice.key, []byte(position.EndBefore)) >= 0 {
				position.Complete = true
				return nil
			}
			inspected++
			position.After = string(choice.key)
			origin, known := origins[choice.origin]
			if !known {
				if e := catalogRead(tx, catalogID("mc/origin-id/", choice.origin), &origin); e != nil {
					return e
				}
				origins[choice.origin] = origin
				if m.skipSite != nil && m.skipSite(origin.Site) {
					quota[choice.origin] = -1
					if kind == 'h' {
						if err := directory.skipPastSite(origin.Site); err != nil {
							return err
						}
					}
					continue
				}
				if origin.ReadyAt > now {
					position.Cooling++
				}
				if origin.ReadyAt <= now {
					if err := m.policy.CheckOrigin(origin.Origin); err == protection.ErrBlocked {
						quota[choice.origin] = -1
						position.ProtectionDeferred++
						continue
					} else if err != nil {
						return err
					}
					if credits == nil {
						quota[choice.origin] = limit
					} else {
						quota[choice.origin] = credits(origin.Origin)
					}
				}
			}
			if quota[choice.origin] <= used[choice.origin] || kind == 'h' && seen[origin.Site] {
				if quota[choice.origin] == 0 && origin.ReadyAt <= now {
					position.HostDeferred++
				}
				continue
			}
			var c Candidate
			if e := catalogRead(tx, catalogID("mc/url/", choice.id), &c); e != nil {
				return e
			}
			if e := m.policy.Check(c.Request.URI); e == protection.ErrBlocked {
				if e = successor(origin, c); e != nil {
					return e
				}
				continue
			} else if e != nil {
				return e
			}
			if m.filter != nil {
				eligible, advance, err := m.filter(tx, c)
				if err != nil {
					return err
				}
				if !eligible {
					if advance {
						if err := successor(origin, c); err != nil {
							return err
						}
					} else if kind == 'h' && m.skipSite != nil && m.skipSite(origin.Site) {
						if err := directory.skipPastSite(origin.Site); err != nil {
							return err
						}
					}
					continue
				}
			}
			rows = append(rows, c)
			used[choice.origin]++
			seen[origin.Site] = true
			if kind == 'h' && len(rows) < limit {
				if e := directory.skipPastSite(origin.Site); e != nil {
					return e
				}
			}
			if kind != 'h' && used[choice.origin] < quota[choice.origin] {
				if e := successor(origin, c); e != nil {
					return e
				}
			}
		}
		global, have, err := directory.peek()
		if err != nil {
			return err
		}
		globalDone := !have || position.EndBefore != "" && bytes.Compare(global.key, []byte(position.EndBefore)) >= 0
		pendingDone := pending.Len() == 0 || position.EndBefore != "" && bytes.Compare((*pending)[0].key, []byte(position.EndBefore)) >= 0
		position.Complete = globalDone && pendingDone
		return nil
	})
	return rows, inspected, err
}

// Canonical comparison does not depend on Go map iteration order.
func catalogSortedIDs(rows []Candidate) []int64 {
	ids := make([]int64, len(rows))
	for n, c := range rows {
		ids[n] = c.Sequence
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (m *originCatalogModel) readView(fn func(*badger.Txn) error) error {
	if m.view != nil {
		return m.view(fn)
	}
	return m.db.View(fn)
}
