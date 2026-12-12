package originfrontier

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

type removalHostIdentity struct {
	id     int64
	digest [32]byte
}

// One existing shard transaction removes receipts, exact counts and projection
// effects together. Both hot outbox cleanup and cold receipt scans use this
// boundary; neither can acknowledge a deletion before its accounting is durable.
type nativeURLRemovalBatch struct {
	removed          int
	store            *SpineStore
	view             *spineView
	batch            *pebble.Batch
	binding          *nativeAccountingProjection
	accounted        bool
	projectedThrough uint64
	removals         map[int64]report.URLRemoval
	identities       map[string]removalHostIdentity
}

func newURLRemovalBatch(s *SpineStore, view *spineView, batch *pebble.Batch, binding *nativeAccountingProjection, accounted bool, through uint64) *nativeURLRemovalBatch {
	return &nativeURLRemovalBatch{store: s, view: view, batch: batch, binding: binding, accounted: accounted, projectedThrough: through, removals: map[int64]report.URLRemoval{}, identities: map[string]removalHostIdentity{}}
}

func (r *nativeURLRemovalBatch) removeURI(ctx context.Context, uri string) error {
	canonical, host, err := report.Normalize(uri)
	if err != nil {
		return err
	}
	key := nativeURLKey(canonical)
	raw, err := r.store.preparedURLValue(r.view, key)
	if err != nil || len(raw) == 0 {
		return err
	}
	var receipt nativeURLReceipt
	if err = json.Unmarshal(raw, &receipt); err != nil {
		return err
	}
	if receipt.ID == 0 || receipt.Host != host || receipt.URI != "" && receipt.URI != canonical {
		return errors.New("native hot cleanup identity mismatch")
	}
	if r.accounted {
		if err = r.store.policy.Check(canonical); !errors.Is(err, protection.ErrBlocked) {
			if err != nil {
				return err
			}
			return errors.New("projected URL cleanup requires an active protection block")
		}
	}
	return r.remove(ctx, key, receipt)
}

// The caller validates identity and current protection before removing a row.
func (r *nativeURLRemovalBatch) remove(ctx context.Context, key []byte, receipt nativeURLReceipt) error {
	index, err := r.store.preparedURLValue(r.view, nativeURLIndex(receipt.ID))
	if err != nil {
		return err
	}
	if receipt.ID == 0 || !bytes.Equal(index, key) {
		return errors.New("native URL removal index mismatch")
	}
	if r.accounted {
		if r.binding == nil {
			return errors.New("native URL cleanup requires its report receiver")
		}
		known := receipt.KnownAt <= r.projectedThrough
		visited := receipt.Responded && receipt.VisitedAt <= r.projectedThrough
		if known {
			identity, ok := r.identities[receipt.Host]
			if !ok {
				id, digest, err := r.binding.receiver.URLAccountingHostIdentity(ctx, receipt.Host)
				if err != nil {
					return err
				}
				identity = removalHostIdentity{id, digest}
				r.identities[receipt.Host] = identity
			}
			if identity.id != 0 {
				removal := r.removals[identity.id]
				removal.Host, removal.HostDigest = identity.id, identity.digest
				removal.Known++
				if visited {
					removal.Visited++
				}
				r.removals[identity.id] = removal
			}
		} else if visited {
			return errors.New("projected response lacks projected discovery")
		}
	}
	for _, counterKey := range [][]byte{nativeURLHost(receipt.Host), nativeURLTotalsKey} {
		raw, err := r.store.preparedURLValue(r.view, counterKey)
		if err != nil {
			return err
		}
		counts, err := decodeNativeURLCounts(raw)
		if err != nil {
			return err
		}
		if counts.Known == 0 || receipt.Responded && counts.Visited == 0 {
			return errors.New("native URL cleanup counter underflow")
		}
		counts.Known--
		if receipt.Responded {
			counts.Visited--
		}
		encoded := encodeNativeURLCounts(counts)
		if counts.Known == 0 && counterKey[0] == 'N' {
			encoded = nil
		}
		if err = preparedURLSet(r.view, r.batch, counterKey, encoded); err != nil {
			return err
		}
	}
	if err := preparedURLSet(r.view, r.batch, key, nil); err != nil {
		return err
	}
	if err := r.batch.Delete(nativeURLIndex(receipt.ID), nil); err != nil {
		return err
	}
	r.removed++
	return nil
}

func (r *nativeURLRemovalBatch) flush() error {
	if len(r.removals) == 0 {
		return nil
	}
	raw, err := r.store.preparedURLValue(r.view, nativeRemovalNextKey)
	if err != nil {
		return err
	}
	var next uint64
	if len(raw) > 0 {
		if len(raw) != 8 {
			return errors.New("invalid native removal sequence")
		}
		next = binary.BigEndian.Uint64(raw)
	}
	if next >= 1<<56 {
		return errors.New("native removal sequence capacity exceeded")
	}
	next++
	event := ReportEffect{Sequence: next, AccountURLs: true}
	ids := make([]int64, 0, len(r.removals))
	for id := range r.removals {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		event.URLRemovals = append(event.URLRemovals, r.removals[id])
	}
	raw, err = json.Marshal(event)
	if err != nil {
		return err
	}
	if err = r.batch.Set(spineKey('D', next), raw, nil); err != nil {
		return err
	}
	var sequence [8]byte
	binary.BigEndian.PutUint64(sequence[:], next)
	if err = preparedURLSet(r.view, r.batch, nativeRemovalNextKey, sequence[:]); err != nil {
		return err
	}
	return r.store.requireFormat(r.batch, 9)
}
