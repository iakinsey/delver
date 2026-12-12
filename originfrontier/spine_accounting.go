package originfrontier

// Native URL receipts and report transitions share the existing shard commit.
// The report receiver acknowledges their effects before disposable outbox data
// is retired; protection cleanup preserves the same accounting boundary.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/protection"
	"math"

	"github.com/cockroachdb/pebble/v2"
	radix "github.com/hashicorp/go-immutable-radix"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

type nativeURLObservation struct {
	Legacy       *report.URLReceipt
	URI          string
	Responded    bool
	TerminalSeen bool
}
type nativeURLReceipt struct {
	ID                uint64 `json:"i"`
	URI               string `json:"u"`
	Host              string `json:"h"`
	Responded         bool   `json:"v,omitempty"`
	TerminalSeen      bool   `json:"s,omitempty"`
	LifecycleObserved bool   `json:"l,omitempty"`
	KnownAt           uint64 `json:"k,omitempty"`
	VisitedAt         uint64 `json:"r,omitempty"`
}
type nativeURLCounts struct{ Known, Visited, Next uint64 }

var nativeURLTotalsKey = []byte("native-url/totals")

func nativeURLKey(uri string) []byte {
	h := sha256.Sum256([]byte(uri))
	return append([]byte{'U'}, h[:]...)
}
func nativeURLIndex(id uint64) []byte {
	k := make([]byte, 9)
	k[0] = 'V'
	binary.BigEndian.PutUint64(k[1:], id)
	return k
}
func nativeURLHost(host string) []byte { return append([]byte{'N'}, []byte(host)...) }
func decodeNativeURLCounts(raw []byte) (nativeURLCounts, error) {
	if len(raw) == 0 {
		return nativeURLCounts{}, nil
	}
	if len(raw) != 24 {
		return nativeURLCounts{}, errors.New("invalid native URL counts")
	}
	return nativeURLCounts{binary.BigEndian.Uint64(raw[:8]), binary.BigEndian.Uint64(raw[8:16]), binary.BigEndian.Uint64(raw[16:])}, nil
}
func encodeNativeURLCounts(c nativeURLCounts) []byte {
	b := make([]byte, 24)
	binary.BigEndian.PutUint64(b[:8], c.Known)
	binary.BigEndian.PutUint64(b[8:16], c.Visited)
	binary.BigEndian.PutUint64(b[16:], c.Next)
	return b
}
func (s *SpineStore) preparedURLValue(view *spineView, key []byte) ([]byte, error) {
	if view.accountingWrites != nil {
		if raw, ok := view.accountingWrites.Get(key); ok {
			return raw.([]byte), nil
		}
	}
	raw, c, e := view.reader.Get(key)
	if errors.Is(e, pebble.ErrNotFound) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	defer c.Close()
	return bytes.Clone(raw), nil
}
func preparedURLSet(view *spineView, batch *pebble.Batch, key, raw []byte) error {
	if len(key) == 33 && key[0] == 'U' {
		view.coldRevision++
		if view.cold != nil {
			view.cold.mark(key)
			if raw == nil {
				if err := view.cold.erase(key); err != nil {
					// Corrupt optional acceleration must not stall cleanup. Drop
					// its owned copy durably; inability to delete remains visible.
					view.cold.failures.Add(1)
					_ = view.cold.close()
					if drop := removeOwnedColdSnapshot(view.cold.root, view.cold.meta.Owner); drop != nil {
						return errors.Join(err, drop)
					}
				}
			}
		}
		if view.coldSealPresent {
			if err := batch.Delete(coldSnapshotSealKey, nil); err != nil {
				return err
			}
			view.coldSealPresent = false
		}
	}
	if raw == nil {
		if e := batch.Delete(key, nil); e != nil {
			return e
		}
	} else if e := batch.Set(key, raw, nil); e != nil {
		return e
	}
	if view.accountingWrites == nil {
		view.accountingWrites = radix.New()
	}
	view.accountingWrites, _, _ = view.accountingWrites.Insert(key, bytes.Clone(raw))
	view.repeatedLookup = view.repeatedLookup.set(key, raw)
	return nil
}

// Called inside a mutation already guarded for every URI. The preparation tree
// lets grouped mutations see prior changes without publishing uncommitted data.
// It is discarded before the committed immutable view reaches readers.
func (s *SpineStore) prepareURLObservations(view *spineView, batch *pebble.Batch, observations []nativeURLObservation) error {
	return s.prepareURLObservationsAt(view, batch, observations, 0, nil)
}
func (s *SpineStore) prepareURLObservationsAt(view *spineView, batch *pebble.Batch, observations []nativeURLObservation, sequence uint64, change func(report.URLTransition)) error {
	if view.cold != nil {
		defer clear(view.cold.scratch[:])
	}
	if len(observations) > 257 {
		return errors.New("bounded native URL observations required")
	}
	if err := s.verifyColdPolicy(); err != nil && s.cold != nil {
		s.cold.failures.Add(1)
	}
	raw, e := s.preparedURLValue(view, nativeURLTotalsKey)
	if e != nil {
		return e
	}
	totals, e := decodeNativeURLCounts(raw)
	if e != nil {
		return e
	}
	changed := false
	for index, o := range observations {
		uri, host, e := report.Normalize(o.URI)
		if o.Legacy != nil {
			if o.URI != "" {
				return errors.New("legacy receipt cannot also supply a URI")
			}
			_, host, e = report.Normalize(site.HTTPURL(o.Legacy.Host))
			uri = ""
			if e == nil && host != o.Legacy.Host {
				return errors.New("legacy receipt hostname is not canonical")
			}
			o.Responded = o.Legacy.Visited
		}
		if e != nil {
			return e
		}
		if !s.buckets[readyBucket(site.Key(host), 4096)] {
			return errors.New("foreign native URL accounting destination")
		}
		key := nativeURLKey(uri)
		if o.Legacy != nil {
			key = append([]byte{'U'}, o.Legacy.Key[:]...)
		}
		var prior nativeURLReceipt
		present, cacheUsed := false, false
		if o.Legacy == nil && view.cold != nil {
			prior, present, cacheUsed = view.cold.receipt(key, host, uri)
		}
		if !cacheUsed {
			raw, e := s.preparedURLValue(view, key)
			if e != nil {
				return e
			}
			present = len(raw) > 0
			if present {
				if e = json.Unmarshal(raw, &prior); e != nil {
					return e
				}
			}
		}
		if present {
			if prior.URI != "" && uri != "" && prior.URI != uri || prior.Host != host || prior.ID == 0 {
				return errors.New("native URL accounting collision or corruption")
			}
		}
		hydrate := present && prior.URI == "" && uri != ""
		if present && (!o.Responded || prior.Responded) && (!o.TerminalSeen || prior.TerminalSeen) && !hydrate {
			continue
		}
		if cacheUsed && present && view.Lifecycle {
			// Compact cold receipts omit lifecycle-only state. A changing URL
			// observation must preserve those primary fields, while unchanged
			// observations retain the existing no-write fast path above.
			primary, err := s.preparedURLValue(view, key)
			if err != nil {
				return err
			}
			if len(primary) == 0 {
				return errors.New("cold receipt lost its primary identity")
			}
			if err = json.Unmarshal(primary, &prior); err != nil {
				return err
			}
		}
		if hydrate {
			prior.URI = uri
		}
		hostKey := nativeURLHost(host)
		raw, e = s.preparedURLValue(view, hostKey)
		if e != nil {
			return e
		}
		counts, e := decodeNativeURLCounts(raw)
		if e != nil {
			return e
		}
		if !present {
			if totals.Next == math.MaxUint64 || totals.Known == math.MaxUint64 || counts.Known == math.MaxUint64 {
				return errors.New("native URL accounting capacity exceeded")
			}
			totals.Next++
			totals.Known++
			counts.Known++
			prior = nativeURLReceipt{ID: totals.Next, URI: uri, Host: host, KnownAt: sequence}
			if e = batch.Set(nativeURLIndex(prior.ID), key, nil); e != nil {
				return e
			}
		}
		if o.TerminalSeen && !prior.TerminalSeen {
			if e = s.requirePreparedFormat(view, batch, 26); e != nil {
				return e
			}
			prior.TerminalSeen = true
		}
		newVisit := o.Responded && !prior.Responded
		if o.Responded && !prior.Responded {
			if totals.Visited == math.MaxUint64 || counts.Visited == math.MaxUint64 {
				return errors.New("native URL response count exceeded")
			}
			prior.Responded = true
			prior.VisitedAt = sequence
			totals.Visited++
			counts.Visited++
		}
		raw, e = json.Marshal(prior)
		if e != nil {
			return e
		}
		if e = preparedURLSet(view, batch, key, raw); e != nil {
			return e
		}
		if e = preparedURLSet(view, batch, hostKey, encodeNativeURLCounts(counts)); e != nil {
			return e
		}
		changed = true
		if change != nil && (!present || newVisit) {
			change(report.URLTransition{Index: uint16(index), Known: !present, Visited: newVisit})
		}
	}
	if !changed {
		return nil
	}
	if e = preparedURLSet(view, batch, nativeURLTotalsKey, encodeNativeURLCounts(totals)); e != nil {
		return e
	}
	return s.requireFormat(batch, 8)
}
func (s *SpineStore) readURLCounts(ctx context.Context, host string) (nativeURLCounts, error) {
	if e := ctx.Err(); e != nil {
		return nativeURLCounts{}, e
	}
	view, e := s.acquireView()
	if e != nil {
		return nativeURLCounts{}, e
	}
	defer view.reader.release()
	key := nativeURLTotalsKey
	if host != "" {
		key = nativeURLHost(host)
	}
	raw, c, e := view.reader.Get(key)
	if errors.Is(e, pebble.ErrNotFound) {
		return nativeURLCounts{}, nil
	}
	if e != nil {
		return nativeURLCounts{}, e
	}
	defer c.Close()
	return decodeNativeURLCounts(raw)
}

// Cleanup uses the insertion-ID index, so a deleted seek cursor remains valid.
// It updates exact counts and removes receipts/indexes in the same owner commit.
func (b *SpinePageBackend) CleanupURLAccounting(ctx context.Context, after uint64, match func(string) bool, remove bool) (cursor uint64, scanned int, done bool, err error) {
	cursor, _, scanned, done, err = b.cleanupURLAccounting(ctx, after, nil, false, match, remove)
	return
}

// The cold cleanup stream walks receipt values directly. Following insertion
// IDs through V required a random U lookup for every retained URL, including
// unrelated sites. A copied exclusive key cursor survives deletion; mutation
// still revalidates selected receipts and their ID indexes in the owner.
func (b *SpinePageBackend) cleanupURLAccountingByKey(ctx context.Context, after []byte, match func(string) bool, remove bool) (cursor []byte, scanned int, done bool, err error) {
	_, cursor, scanned, done, err = b.cleanupURLAccounting(ctx, 0, after, true, match, remove)
	return
}

func (b *SpinePageBackend) cleanupURLAccounting(ctx context.Context, after uint64, afterKey []byte, keyOrder bool, match func(string) bool, remove bool) (cursor uint64, keyCursor []byte, scanned int, done bool, err error) {
	cursor = after
	keyCursor = bytes.Clone(afterKey)
	if err = ctx.Err(); err != nil {
		return
	}
	if remove {
		// A rejected startup cache still exists physically. It must not be
		// skipped just because no current reader is using it.
		if err = b.Store.cleanInactiveColdSnapshot(); err != nil {
			return
		}
	}
	if keyOrder && len(afterKey) != 0 && (len(afterKey) != 33 || afterKey[0] != 'U') {
		return cursor, keyCursor, 0, false, errors.New("invalid native URL receipt seek cursor")
	}
	binding := b.Store.accountingProjection.Load()
	selector, _ := ctx.Value(nativeAccountingSelectorKey{}).(*nativeAccountingSelector)
	var activeSelector *nativeAccountingSelector
	var policyFence func() error
	if selector != nil {
		activeSelector, policyFence = selector.active, selector.fence
		if activeSelector == nil {
			p := b.Store.policy.RecoveryPolicy()
			var e error
			activeSelector, e = newNativeAccountingSelector(p.Entries, p.Targets)
			if e != nil {
				return cursor, keyCursor, 0, false, e
			}
			policyFence = b.Store.policy.WriteFence()
		}
	}
	var projectedThrough uint64
	if remove && binding != nil {
		if after == 0 && len(afterKey) == 0 && b.Store.policy != nil {
			if e := b.Store.policy.WaitWrites(ctx); e != nil {
				return cursor, keyCursor, 0, false, e
			}
		}
		position, e := binding.receiver.ReportSourceCheckpoint(ctx, binding.source)
		if e != nil {
			return cursor, keyCursor, 0, false, e
		}
		if position < 0 {
			return cursor, keyCursor, 0, false, errors.New("invalid accounting receiver checkpoint")
		}
		projectedThrough = uint64(position)
	}
	if match == nil {
		return cursor, keyCursor, 0, false, errors.New("URL accounting matcher required")
	}
	if after == math.MaxUint64 {
		return cursor, keyCursor, 0, true, nil
	}
	type selectedRemoval struct {
		key, raw []byte
		receipt  nativeURLReceipt
	}
	var selected []selectedRemoval
	var scanMode []byte
	checkBlocked := func(receipt nativeURLReceipt, key []byte) error {
		if len(scanMode) > 0 {
			location := receipt.URI
			if location == "" {
				location = site.HTTPURL(receipt.Host)
			}
			blockedErr := b.Store.policy.Check(location)
			if receipt.URI == "" && activeSelector != nil {
				if e := policyFence(); e != nil {
					return e
				}
				if activeSelector.matches(receipt.Host, key) {
					blockedErr = protection.ErrBlocked
				}
			}

			if e := blockedErr; !errors.Is(e, protection.ErrBlocked) {
				if e != nil {
					return e
				}
				return errors.New("projected URL cleanup requires an active protection block")
			}
		}
		return nil
	}
	process := func(view *spineView) error {
		if policyFence != nil {
			if e := policyFence(); e != nil {
				return e
			}
		}
		mode, e := b.Store.preparedURLValue(view, []byte("native-url/projected"))
		if e != nil {
			return e
		}
		if len(mode) > 0 && mode[0] == 2 {
			return errors.New("native URL accounting cutover is incomplete; cleanup must retry")
		}
		if remove && len(mode) > 0 && binding == nil {
			return errors.New("native URL cleanup requires its report receiver")
		}
		scanMode = bytes.Clone(mode)
		lower, upper := nativeURLIndex(after+1), []byte{'W'}
		if keyOrder {
			lower, upper = []byte{'U'}, []byte{'V'}
			if len(afterKey) != 0 {
				lower = afterKey
			}
		}
		it, e := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
		if e != nil {
			return e
		}
		defer it.Close()
		totalBytes := 0
		for it.First(); it.Valid() && scanned < 128; it.Next() {
			if e = ctx.Err(); e != nil {
				return e
			}
			var id uint64
			var key, raw []byte
			if keyOrder {
				if len(it.Key()) != 33 || it.Key()[0] != 'U' {
					return errors.New("invalid native URL receipt key")
				}
				if bytes.Equal(it.Key(), afterKey) {
					continue
				}
				key, raw = it.Key(), it.Value()
			} else {
				if len(it.Key()) != 9 || len(it.Value()) != 33 || it.Value()[0] != 'U' {
					return errors.New("invalid native URL cleanup index")
				}
				id = binary.BigEndian.Uint64(it.Key()[1:])
				key = it.Value()
				raw, e = b.Store.preparedURLValue(view, key)
				if e != nil {
					return e
				}
			}
			if len(raw) == 0 {
				return errors.New("native URL cleanup receipt missing")
			}
			if scanned > 0 && totalBytes+len(raw) > 8<<20 {
				break
			}
			totalBytes += len(raw)
			var receipt nativeURLReceipt
			if e = json.Unmarshal(raw, &receipt); e != nil {
				return e
			}
			if receipt.ID == 0 || !keyOrder && receipt.ID != id || receipt.URI != "" && !bytes.Equal(key, nativeURLKey(receipt.URI)) {
				return errors.New("native URL cleanup identity mismatch")
			}
			if receipt.URI == "" && selector == nil {
				return errors.New("legacy URL accounting requires explicit protection targets")
			}
			matches := false
			if selector != nil {
				matches = selector.matches(receipt.Host, key)
			} else {
				matches = match(receipt.URI)
			}
			if matches {
				if !remove {
					return errors.New("matching native URL accounting remains")
				}
				if e = checkBlocked(receipt, key); e != nil {
					return e
				}
				selected = append(selected, selectedRemoval{key: bytes.Clone(key), raw: bytes.Clone(raw), receipt: receipt})
			}
			cursor = receipt.ID
			keyCursor = append(keyCursor[:0], key...)
			scanned++
		}
		if e = it.Error(); e != nil {
			return e
		}
		done = !it.Valid()
		return nil
	}
	// Cold reads are bounded but can wait on storage. They do not mutate
	// anything and must not own the shard mailbox while unrelated deliveries
	// are waiting to commit. Only matching receipts enter that mailbox below.
	v, e := b.Store.acquireSpineView(true)
	if e != nil {
		return cursor, keyCursor, 0, false, e
	}
	snapshot := *v
	snapshot.accountingWrites = nil
	err = process(&snapshot)
	v.reader.release()
	if err == nil && remove && len(selected) > 0 {
		err = b.Store.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error {
			if policyFence != nil {
				if err := policyFence(); err != nil {
					return err
				}
			}
			mode, err := b.Store.preparedURLValue(view, []byte("native-url/projected"))
			if err != nil {
				return err
			}
			if !bytes.Equal(mode, scanMode) {
				return protection.ErrChanged
			}
			removals := newURLRemovalBatch(b.Store, view, batch, binding, len(mode) > 0, projectedThrough)
			for _, row := range selected {
				if err := ctx.Err(); err != nil {
					return err
				}
				raw, err := b.Store.preparedURLValue(view, row.key)
				if err != nil {
					return err
				}
				if len(raw) == 0 {
					index, err := b.Store.preparedURLValue(view, nativeURLIndex(row.receipt.ID))
					if err != nil {
						return err
					}
					if len(index) > 0 {
						return errors.New("native URL cleanup receipt missing")
					}
					continue // another cleanup already removed this exact receipt
				}
				if !bytes.Equal(raw, row.raw) {
					return protection.ErrChanged
				}
				if err := checkBlocked(row.receipt, row.key); err != nil {
					return err
				}
				if err := removals.remove(ctx, row.key, row.receipt); err != nil {
					return err
				}
			}
			return removals.flush()
		}}).err
	}
	if err != nil {
		cursor, scanned, done = after, 0, false
		keyCursor = bytes.Clone(afterKey)
	}

	return
}

type nativeAccountingProjection struct {
	receiver *report.Store
	source   string
}

func (s *SpineStore) bindURLAccountingProjection(receiver *report.Store, source string) error {
	if receiver == nil || source == "" {
		return errors.New("accounting report receiver and identity required")
	}
	prior := s.accountingProjection.Load()
	if prior != nil {
		if prior.receiver != receiver || prior.source != source {
			return errors.New("accounting projection already bound")
		}
		return nil
	}
	next := &nativeAccountingProjection{receiver: receiver, source: source}
	if !s.accountingProjection.CompareAndSwap(nil, next) {
		return s.bindURLAccountingProjection(receiver, source)
	}
	return nil
}
