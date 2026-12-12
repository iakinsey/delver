package frontiercodec

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
)

type originDelay struct {
	Origin string
	Until  int64
}

func delayKey(origin string) []byte { return append([]byte("origin-delay/"), originID(origin)...) }
func dueKey(origin string, until int64) []byte {
	return append(append([]byte("origin-due/"), number(uint64(until))...), originID(origin)...)
}

// DelayOrigin changes at most sixteen stream heads, independent of the number
// of URLs behind the origin. Zero wakes it immediately. The caller owns the
// individual physical shard's mutation lock.
func (s HotCold) DelayOrigin(ctx context.Context, origin string, until int64) error {
	if origin == "" || until < 0 {
		return errors.New("invalid origin readiness")
	}
	o := overlay{s.Engine, map[string]Mutation{}}
	key := delayKey(origin)
	if raw, err := o.get(ctx, key); err == nil {
		var old originDelay
		if err = json.Unmarshal(raw, &old); err != nil {
			return err
		}
		if old.Origin != origin {
			return errors.New("origin identity hash collision")
		}
		o.del(dueKey(origin, old.Until))
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if until > 0 {
		raw, err := json.Marshal(originDelay{origin, until})
		if err != nil {
			return err
		}
		o.set(key, raw)
		o.set(dueKey(origin, until), raw)
	} else {
		o.del(key)
	}
	prefix := append([]byte("origin-head/"), originID(origin)...)
	rows, err := s.Engine.Scan(ctx, prefix, nil, 128)
	if err != nil {
		return err
	}
	if len(rows) > 16 {
		return errors.New("origin stream bound violated")
	}
	for _, row := range rows {
		var head hotHead
		if err = json.Unmarshal(row.Value, &head); err != nil {
			return err
		}
		if until > 0 {
			o.del(head.Ready)
			continue
		}
		view := head.View
		if len(view) == 0 {
			// Compatibility with earlier laboratory fixtures; no URL history scan.
			raw, err := s.Engine.Get(ctx, identity("url/", head.ID))
			if err != nil {
				return err
			}
			var cold coldIdentity
			if err = json.Unmarshal(raw, &cold); err != nil {
				return err
			}
			view, err = json.Marshal(Head{ID: head.ID, Origin: cold.Origin, Site: cold.Site, Order: head.Ready[len("head/")+2 : len(head.Ready)-32]})
			if err != nil {
				return err
			}
		}
		var checked Head
		if err = json.Unmarshal(view, &checked); err != nil {
			return err
		}
		if checked.Origin != origin {
			return errors.New("origin identity hash collision")
		}
		o.set(head.Ready, view)
	}
	mutations := make([]Mutation, 0, len(o.writes))
	for _, m := range o.writes {
		mutations = append(mutations, m)
	}
	return s.Engine.Commit(ctx, mutations)
}

// AdvanceDue visits a bounded number of delayed origins. Ready selection never
// traverses cooling origins or their URL payloads. Each wake is a separate
// atomic commit; interruption leaves the unprocessed due entries durable.
func (s HotCold) AdvanceDue(ctx context.Context, now int64, limit int) (int, error) {
	if limit < 1 || limit > 128 || now < 0 {
		return 0, errorsLimit
	}
	prefix := []byte("origin-due/")
	rows, err := s.Engine.Scan(ctx, prefix, nil, limit)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, row := range rows {
		if len(row.Key) != len(prefix)+8+32 {
			return done, errors.New("invalid delayed origin key")
		}
		if int64(binary.BigEndian.Uint64(row.Key[len(prefix):])) > now {
			break
		}
		var delay originDelay
		if err = json.Unmarshal(row.Value, &delay); err != nil {
			return done, err
		}
		if delay.Until > now {
			return done, errors.New("delayed origin key mismatch")
		}
		if err = s.DelayOrigin(ctx, delay.Origin, 0); err != nil {
			return done, err
		}
		done++
	}
	return done, nil
}
