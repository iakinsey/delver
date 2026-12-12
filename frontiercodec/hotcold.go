package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"
)

// HotCold measures the same maintained-head model on either key/value engine.
// This screening model owns no queues, permits, or application acknowledgments.
type HotCold struct{ Engine Engine }

type coldIdentity struct {
	URI           string `json:"uri"`
	Origin        string `json:"origin"`
	Site          string `json:"site"`
	ReferenceOnly bool   `json:"reference_only,omitempty"`
}

func splitRecord(row Pending) (cold, hot []byte, err error) {
	cold, err = json.Marshal(coldIdentity{URI: row.URI, Origin: row.Origin, Site: row.Site})
	if err != nil {
		return
	}
	row.URI, row.Origin, row.Site = "", "", ""
	hot, err = json.Marshal(row)
	return
}

func (s HotCold) Load(ctx context.Context, id int64) (Pending, error) {
	return LoadPending(ctx, s.Engine, id)
}

func LoadPending(ctx context.Context, reader Reader, id int64) (row Pending, err error) {
	cold, err := reader.Get(ctx, identity("url/", id))
	if err != nil {
		return row, err
	}
	hot, err := reader.Get(ctx, identity("state/", id))
	if err != nil {
		return row, err
	}
	var fixed coldIdentity
	if err = json.Unmarshal(cold, &fixed); err != nil {
		return row, err
	}
	if err = json.Unmarshal(hot, &row); err != nil {
		return row, err
	}
	row.URI, row.Origin, row.Site = fixed.URI, fixed.Origin, fixed.Site
	return
}

func equalOrders(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !bytes.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

func number(v uint64) []byte                  { var b [8]byte; binary.BigEndian.PutUint64(b[:], v); return b[:] }
func identity(prefix string, id int64) []byte { return append([]byte(prefix), number(uint64(id))...) }
func originID(origin string) []byte           { h := sha256.Sum256([]byte(origin)); return h[:] }

type overlay struct {
	e      Engine
	writes map[string]Mutation
}

func (o *overlay) get(ctx context.Context, key []byte) ([]byte, error) {
	if m, ok := o.writes[string(key)]; ok {
		if m.Delete {
			return nil, ErrNotFound
		}
		return m.Value, nil
	}
	return o.e.Get(ctx, key)
}
func (o *overlay) set(key, value []byte) {
	o.writes[string(key)] = Mutation{Record: Record{key, value}}
}
func (o *overlay) del(key []byte) {
	o.writes[string(key)] = Mutation{Record: Record{Key: key}, Delete: true}
}
func (o *overlay) first(ctx context.Context, prefix []byte) (Record, error) {
	var best Record
	var after []byte
	for {
		rows, err := o.e.Scan(ctx, prefix, after, 128)
		if err != nil {
			return best, err
		}
		for _, r := range rows {
			if _, changed := o.writes[string(r.Key)]; !changed {
				best = r
				break
			}
		}
		if best.Key != nil || len(rows) < 128 {
			break
		}
		after = append(after[:0], rows[len(rows)-1].Key...)
	}
	for _, m := range o.writes {
		if !m.Delete && bytes.HasPrefix(m.Key, prefix) && (best.Key == nil || bytes.Compare(m.Key, best.Key) < 0) {
			best = m.Record
		}
	}
	if best.Key == nil {
		return best, ErrNotFound
	}
	return best, nil
}

type hotHead struct {
	Pending, Ready []byte
	ID             int64
	View           []byte
}

// Apply must execute under its physical shard's ownership lock. It commits
// primary rows, exact-lookup references, pending keys, and affected heads once.
func (s HotCold) Apply(ctx context.Context, rows []Pending) error {
	if len(rows) > 128 {
		return errors.New("hot/cold mutation exceeds 128 records")
	}
	o := overlay{s.Engine, map[string]Mutation{}}
	type stream struct {
		origin   string
		class    int
		strategy string
	}
	affected := map[stream]bool{}
	queueKey := func(row Pending, strategy string) []byte {
		p := append([]byte("pending/"), originID(row.Origin)...)
		p = append(p, byte(row.Class), strategy[0])
		p = append(p, row.Orders[strategy]...)
		return append(p, number(uint64(row.ID))...)
	}
	for _, row := range rows {
		if row.ID <= 0 || row.URI == "" || row.Origin == "" || row.Site == "" || row.Class < 0 || row.Class > 3 {
			return errors.New("invalid hot/cold URL record")
		}
		oldRaw, err := o.get(ctx, identity("url/", row.ID))
		unchangedOrder := false
		promoteReference := false
		if err == nil {
			var fixed coldIdentity
			if err = json.Unmarshal(oldRaw, &fixed); err != nil {
				return err
			}
			if fixed.URI != row.URI || fixed.Origin != row.Origin || fixed.Site != row.Site {
				return errors.New("stable ID reassigned")
			}
			state, e := o.get(ctx, identity("state/", row.ID))
			if errors.Is(e, ErrNotFound) && fixed.ReferenceOnly {
				promoteReference = true
			} else if e != nil {
				return e
			}
			var old Pending
			if !promoteReference {
				if e = json.Unmarshal(state, &old); e != nil {
					return e
				}
			}
			old.URI, old.Origin, old.Site = fixed.URI, fixed.Origin, fixed.Site
			unchangedOrder = old.Queued && row.Queued && old.Class == row.Class && equalOrders(old.Orders, row.Orders)
			if old.Queued && !unchangedOrder {
				for strategy := range old.Orders {
					o.del(queueKey(old, strategy))
					affected[stream{old.Origin, old.Class, strategy}] = true
				}
			}
		} else if err != ErrNotFound {
			return err
		}
		if oldRaw == nil {
			hash := sha256.Sum256([]byte(row.URI))
			lookup := append([]byte("exact/"), hash[:]...)
			var ids []int64
			if raw, e := o.get(ctx, lookup); e == nil {
				if e = json.Unmarshal(raw, &ids); e != nil {
					return e
				}
			} else if e != ErrNotFound {
				return e
			}
			found := false
			for _, id := range ids {
				if id == row.ID {
					found = true
					continue
				}
				raw, e := o.get(ctx, identity("url/", id))
				if e != nil {
					return e
				}
				var other coldIdentity
				if e = json.Unmarshal(raw, &other); e != nil {
					return e
				}
				if other.URI == row.URI {
					return errors.New("URL has conflicting stable identity")
				}
			}
			if !found {
				ids = append(ids, row.ID)
				raw, e := json.Marshal(ids)
				if e != nil {
					return e
				}
				o.set(lookup, raw)
			}
		}

		cold, data, err := splitRecord(row)
		if err != nil {
			return err
		}
		if oldRaw == nil || promoteReference {
			o.set(identity("url/", row.ID), cold)
		}
		o.set(identity("state/", row.ID), data)
		if !row.Queued || unchangedOrder {
			continue
		}
		for strategy, order := range row.Orders {
			if len(strategy) != 1 || !bytes.ContainsAny([]byte(strategy), "bdht") || len(order) == 0 || len(order) > 1024 {
				return errors.New("invalid traversal key")
			}
			o.set(queueKey(row, strategy), number(uint64(row.ID)))
			affected[stream{row.Origin, row.Class, strategy}] = true
		}
	}
	for st := range affected {
		prefix := append([]byte("pending/"), originID(st.origin)...)
		prefix = append(prefix, byte(st.class), st.strategy[0])
		marker := append([]byte("origin-head/"), prefix[len("pending/"):]...)
		if raw, e := o.get(ctx, marker); e == nil {
			var old hotHead
			if e = json.Unmarshal(raw, &old); e != nil {
				return e
			}
			o.del(old.Ready)
		} else if e != ErrNotFound {
			return e
		}
		head, e := o.first(ctx, prefix)
		if e == ErrNotFound {
			o.del(marker)
			continue
		}
		if e != nil {
			return e
		}
		ready := append([]byte("head/"), byte(st.class), st.strategy[0])
		ready = append(ready, head.Key[len(prefix):len(head.Key)-8]...)
		ready = append(ready, originID(st.origin)...)
		id := int64(binary.BigEndian.Uint64(head.Value))
		primary, e := o.get(ctx, identity("url/", id))
		if e != nil {
			return e
		}
		var selected coldIdentity
		if e = json.Unmarshal(primary, &selected); e != nil {
			return e
		}

		view, e := json.Marshal(Head{ID: id, Origin: selected.Origin, Site: selected.Site, Order: head.Key[len(prefix) : len(head.Key)-8]})
		if e != nil {
			return e
		}
		data, e := json.Marshal(hotHead{Pending: head.Key, Ready: ready, ID: id, View: view})
		if e != nil {
			return e
		}
		o.set(marker, data)
		if raw, err := o.get(ctx, delayKey(st.origin)); err == nil {
			var delay originDelay
			if err = json.Unmarshal(raw, &delay); err != nil {
				return err
			}
			if delay.Origin != st.origin {
				return errors.New("origin identity hash collision")
			}
		} else if errors.Is(err, ErrNotFound) {
			o.set(ready, view)
		} else {
			return err
		}
	}
	mutations := make([]Mutation, 0, len(o.writes))
	for _, m := range o.writes {
		mutations = append(mutations, m)
	}
	sort.Slice(mutations, func(i, j int) bool { return bytes.Compare(mutations[i].Key, mutations[j].Key) < 0 })
	return s.Engine.Commit(ctx, mutations)
}

// HeadPage exposes a bounded, resumable directory pass. Rejected origins cost
// one small head record, never a decode of their pending URL prefix/history.
func (s HotCold) HeadPage(ctx context.Context, class int, strategy string, after []byte, admit func(string) bool, limits ...int) ([]Head, []byte, error) {
	return ReadOriginHeads(ctx, s.Engine, class, strategy, after, admit, limits...)
}

func ReadOriginHeads(ctx context.Context, reader Reader, class int, strategy string, after []byte, admit func(string) bool, limits ...int) (heads []Head, cursor []byte, err error) {
	if class < 0 || class > 3 || len(strategy) != 1 || admit == nil {
		return nil, nil, errors.New("invalid head query")
	}
	want := 128
	if len(limits) > 1 {
		return nil, nil, errorsLimit
	}
	if len(limits) == 1 {
		want = limits[0]
	}
	if want < 1 || want > 128 {
		return nil, nil, errorsLimit
	}
	prefix := append([]byte("head/"), byte(class), strategy[0])
	rows, err := reader.Scan(ctx, prefix, after, 128)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range rows {
		var head Head
		if err = json.Unmarshal(r.Value, &head); err != nil {
			return nil, nil, err
		}
		if admit(head.Origin) {
			heads = append(heads, head)
		}
		cursor = append(cursor[:0], r.Key...)
		if len(heads) == want {
			break
		}
	}
	return
}
