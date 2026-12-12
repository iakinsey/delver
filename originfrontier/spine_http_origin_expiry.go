package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

var nativeOriginExpiryPrefix = []byte("native-http/expiry/")

// Failure counters and cooldowns have independent lifetimes. Retire the
// shared record only after both expire; permanent counters have no deadline.
func nativeOriginExpiry(state nativeHTTPOrigin) int64 {
	if state.Failures > 0 && state.ExpiresAt == 0 {
		return 0
	}
	return max(state.ExpiresAt, state.Until)
}
func nativeOriginExpiryKey(state nativeHTTPOrigin) []byte {
	key := make([]byte, len(nativeOriginExpiryPrefix)+8+sha256.Size)
	copy(key, nativeOriginExpiryPrefix)
	binary.BigEndian.PutUint64(key[len(nativeOriginExpiryPrefix):], uint64(nativeOriginExpiry(state)))
	h := sha256.Sum256([]byte(state.Origin))
	copy(key[len(nativeOriginExpiryPrefix)+8:], h[:])
	return key
}

// ExpireHTTPOrigins walks only due entries, never URL history. Selection and
// request admission already honor deadlines if this bounded pass runs later.
func (s *SpineStore) ExpireHTTPOrigins(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit < 1 || limit > 128 || now.UnixNano() < 1 {
		return 0, errors.New("bounded HTTP origin expiry and positive clock required")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	fence := s.policy.WriteFence()
	view, err := s.acquireSpineView(true)
	if err != nil {
		return 0, err
	}
	type due struct {
		key    []byte
		origin string
	}
	var rows []due
	func() {
		defer view.reader.release()
		it, e := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: nativeOriginExpiryPrefix, UpperBound: []byte("native-http/expiry0")})
		if e != nil {
			err = e
			return
		}
		defer it.Close()
		for it.First(); it.Valid() && len(rows) < limit; it.Next() {
			if e = ctx.Err(); e != nil {
				err = e
				return
			}
			key := it.Key()
			if len(key) != len(nativeOriginExpiryPrefix)+8+sha256.Size {
				err = errors.New("invalid HTTP origin expiry key")
				return
			}
			at := binary.BigEndian.Uint64(key[len(nativeOriginExpiryPrefix):])
			if at > uint64(now.UnixNano()) {
				break
			}
			origin := string(it.Value())
			expected := nativeOriginExpiryKey(nativeHTTPOrigin{Origin: origin, Until: int64(at)})
			if at == 0 || !bytes.Equal(expected, key) {
				err = errors.New("invalid HTTP origin expiry identity")
				return
			}
			rows = append(rows, due{bytes.Clone(key), origin})
		}
		err = it.Error()
	}()
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	removed := 0
	err = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		if e := fence(); e != nil {
			return e
		}
		return commit()
	}, apply: func(v *spineView, batch *pebble.Batch) error {
		for _, row := range rows {
			if e := ctx.Err(); e != nil {
				return e
			}
			raw, e := s.preparedURLValue(v, nativeHTTPOriginKey(row.origin))
			if e != nil {
				return e
			}
			if len(raw) > 0 {
				state, e := decodeNativeHTTPOrigin(raw, row.origin)
				if e != nil {
					return e
				}
				expiry := nativeOriginExpiry(state)
				if expiry > 0 && expiry <= now.UnixNano() && bytes.Equal(nativeOriginExpiryKey(state), row.key) {
					if e = s.setNativeOriginState(v, batch, nativeHTTPOrigin{Origin: row.origin}); e != nil {
						return e
					}
					removed++
				}
			}
			// Stale entries are safe to retire independently of a newer state.
			if e = preparedURLSet(v, batch, row.key, nil); e != nil {
				return e
			}
		}
		return nil
	}}).err
	if err != nil {
		return 0, err
	}
	return removed, nil
}
