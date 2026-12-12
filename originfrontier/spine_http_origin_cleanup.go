package originfrontier

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

func (s *SpineStore) cleanupHTTPOrigins(ctx context.Context, after string, match func(string) bool, remove bool) (next string, scanned int, done bool, err error) {
	return s.cleanupHTTPOriginRecords(ctx, after, match, remove, false)
}

func (s *SpineStore) cleanupHTTPOriginRecords(ctx context.Context, after string, match func(string) bool, remove, expiry bool) (next string, scanned int, done bool, err error) {
	next = after
	prefix := []byte("native-http/origin/")
	upper := []byte("native-http/origin0")
	if expiry {
		prefix = nativeOriginExpiryPrefix
		upper = []byte("native-http/expiry0")
	}
	if match == nil || after != "" && !bytes.HasPrefix([]byte(after), prefix) {
		return after, 0, false, errors.New("HTTP origin cleanup matcher and cursor required")
	}
	if err = ctx.Err(); err != nil {
		return
	}
	fence := s.policy.WriteFence()
	view, e := s.acquireSpineView(true)
	if e != nil {
		return after, 0, false, e
	}
	type entry struct {
		key, raw []byte
		origin   string
	}
	var drops []entry
	func() {
		defer view.reader.release()
		iter, e := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
		if e != nil {
			err = e
			return
		}
		defer iter.Close()
		if after == "" {
			iter.First()
		} else {
			iter.SeekGE([]byte(after))
			if iter.Valid() && bytes.Equal(iter.Key(), []byte(after)) {
				iter.Next()
			}
		}
		size := 0
		for iter.Valid() && scanned < 64 {
			if e = ctx.Err(); e != nil {
				err = e
				return
			}
			raw := iter.Value()
			if scanned > 0 && size+len(raw) > maximumPageEventBytes {
				break
			}
			size += len(raw)
			var state nativeHTTPOrigin
			var expected []byte
			if expiry {
				if len(iter.Key()) != len(prefix)+8+32 {
					err = errors.New("invalid HTTP expiry cleanup key")
					return
				}
				state.Origin = string(raw)
				state.Until = int64(binary.BigEndian.Uint64(iter.Key()[len(prefix):]))
				if state.Until < 1 {
					err = errors.New("invalid HTTP expiry cleanup deadline")
					return
				}
				if _, e = decodeNativeHTTPOrigin(nil, state.Origin); e != nil {
					err = e
					return
				}
				expected = nativeOriginExpiryKey(state)
			} else {
				if e = json.Unmarshal(raw, &state); e != nil {
					err = e
					return
				}
				if _, e = decodeNativeHTTPOrigin(raw, state.Origin); e != nil {
					err = e
					return
				}
				expected = nativeHTTPOriginKey(state.Origin)
			}
			if !bytes.Equal(iter.Key(), expected) {
				err = errors.New("HTTP origin cleanup identity mismatch")
				return
			}

			scanned++
			next = string(iter.Key())
			if match(state.Origin) {
				if !remove {
					err = errors.New("matching HTTP origin state remains")
					return
				}
				drops = append(drops, entry{bytes.Clone(iter.Key()), bytes.Clone(raw), state.Origin})
			}
			iter.Next()
		}
		err = iter.Error()
		done = !iter.Valid()
	}()
	protection.CleanupScanned(ctx, int64(scanned))
	if err != nil {
		return after, scanned, false, err
	}
	if len(drops) == 0 {
		return next, scanned, done, fence()
	}
	err = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		if e := fence(); e != nil {
			return e
		}
		return commit()
	}, apply: func(v *spineView, batch *pebble.Batch) error {
		changed := false
		for _, drop := range drops {
			current, e := s.preparedURLValue(v, drop.key)
			if e != nil {
				return e
			}
			if !bytes.Equal(current, drop.raw) {
				continue
			}
			if expiry {
				e = preparedURLSet(v, batch, drop.key, nil)
			} else {
				e = s.setNativeOriginState(v, batch, nativeHTTPOrigin{Origin: drop.origin})
			}
			if e != nil {
				return e
			}
			changed = true
		}
		if !changed {
			return errSpineAlreadyCommitted
		}
		return nil
	}}).err
	if err != nil {
		return after, scanned, false, err
	}
	return
}
func (s *SpineStore) cleanHTTPOrigins(ctx context.Context, match func(string) bool, remove bool) error {
	for _, expiry := range []bool{false, true} {
		cursor := ""
		for {
			next, _, done, err := s.cleanupHTTPOriginRecords(ctx, cursor, match, remove, expiry)
			if err != nil {
				return err
			}
			if done {
				break
			}
			if next <= cursor {
				return errors.New("HTTP origin cleanup cursor did not advance")
			}
			cursor = next
		}
	}
	return nil
}
