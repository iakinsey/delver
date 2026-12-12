package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

// Activity references contain only their exact URL and unfinished delivery
// identity. Cleanup and frozen-shard verification inspect them in bounded pages.
func (s *SpineStore) cleanupLifecycleActivity(ctx context.Context, after string, match func(string) bool, remove bool) (next string, scanned int, done bool, err error) {
	return s.cleanupLifecycleReferences(ctx, []byte("lifecycle/active/"), after, match, remove)
}

func (s *SpineStore) cleanupLifecycleReferences(ctx context.Context, prefix []byte, after string, match func(string) bool, remove bool) (next string, scanned int, done bool, err error) {
	next = after
	if match == nil || after != "" && !bytes.HasPrefix([]byte(after), prefix) {
		return after, 0, false, errors.New("activity cleanup matcher and valid cursor required")
	}
	if err = ctx.Err(); err != nil {
		return
	}
	fence := s.policy.WriteFence()
	v, e := s.acquireSpineView(true)
	if e != nil {
		return after, 0, false, e
	}
	type entry struct{ key, raw []byte }
	var drops []entry
	func() {
		defer v.reader.release()
		iter, e := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: append(append([]byte(nil), prefix[:len(prefix)-1]...), byte(prefix[len(prefix)-1]+1))})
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
			uri, _, parseError := readLifecycleAnalysisReference(raw)
			if parseError != nil {
				err = parseError
				return
			}
			key := iter.Key()
			h := sha256.Sum256([]byte(uri))
			expected := append(append([]byte(nil), prefix...), h[:]...)
			valid := bytes.HasPrefix(key, expected)
			if string(prefix) == "lifecycle/active/" {
				valid = valid && ((len(key) == len(expected)+10 && key[len(expected)] == 'p') || (len(key) == len(expected)+33 && key[len(expected)] == 'a'))
			} else {
				valid = valid && len(key) == len(expected)+sha256.Size
			}
			if !valid {
				err = errors.New("invalid lifecycle activity identity")
				return
			}

			scanned++
			next = string(key)
			if match(uri) {
				if !remove {
					err = errors.New("matching lifecycle activity remains")
					return
				}
				drops = append(drops, entry{bytes.Clone(key), bytes.Clone(raw)})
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
			if e = preparedURLSet(v, batch, drop.key, nil); e != nil {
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

func (s *SpineStore) cleanLifecycleActivity(ctx context.Context, match func(string) bool, remove bool) error {
	for _, prefix := range [][]byte{[]byte("lifecycle/active/"), []byte("lifecycle/finished/")} {
		cursor := ""
		for {
			next, _, done, err := s.cleanupLifecycleReferences(ctx, prefix, cursor, match, remove)
			if err != nil {
				return err
			}
			if done {
				break
			}
			if next <= cursor {
				return errors.New("activity cleanup cursor did not advance")
			}
			cursor = next
		}
	}
	return nil
}

// Replay proofs are needed only while the active-page migration can revisit an
// outbox. They are retired in bounded passes after its durable cursor finishes.
func (s *SpineStore) RetireLifecycleActivityProofs(ctx context.Context) (int, error) {
	v, e := s.acquireView()
	if e != nil {
		return 0, e
	}
	_, closer, e := v.reader.Get(lifecycleActivityCursorKey)
	if e == nil {
		closer.Close()
		v.reader.release()
		return 0, nil
	}
	v.reader.release()
	if !errors.Is(e, pebble.ErrNotFound) {
		return 0, e
	}
	_, n, _, e := s.cleanupLifecycleReferences(ctx, []byte("lifecycle/finished/"), "", func(string) bool { return true }, true)
	return n, e
}
