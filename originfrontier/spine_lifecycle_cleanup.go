package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

type lifecycleCleanupRow struct {
	key, raw      []byte
	row           terminalWorkState
	drop, changed bool
}

// Lifecycle cleanup uses the same bounded read/authoritative-commit pattern as
// existing metadata cleanup. Cold scans never run inside the writer mailbox.
func (s *SpineStore) CleanupLifecycle(ctx context.Context, after string, match func(string) bool, remove bool) (next string, scanned int, done bool, err error) {
	next = after
	if match == nil {
		return after, 0, false, errors.New("immutable lifecycle cleanup matcher required")
	}
	if err = ctx.Err(); err != nil {
		return
	}
	prefix := []byte("lifecycle/terminal/")
	upper := []byte("lifecycle/terminal0")
	if after != "" && (!bytes.HasPrefix([]byte(after), prefix) || len(after) != len(prefix)+sha256.Size) {
		return after, 0, false, errors.New("invalid lifecycle cleanup cursor")
	}
	fence := s.policy.WriteFence()
	view, e := s.acquireSpineView(true)
	if e != nil {
		return after, 0, false, e
	}
	var rows []lifecycleCleanupRow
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
			var row terminalWorkState
			if e = json.Unmarshal(raw, &row); e != nil {
				err = e
				return
			}
			if row.Version != 1 || !bytes.Equal(iter.Key(), lifecycleRecordKey(row.Work.URL)) {
				err = errors.New("invalid terminal cleanup identity")
				return
			}
			cleaned, drop, changed, e := cleanStoredRequest(StoredRequest{Work: row.Work}, match)
			if e != nil {
				err = e
				return
			}
			scanned++
			next = string(iter.Key())
			if drop || changed {
				if !remove {
					err = errors.New("matching lifecycle metadata remains")
					return
				}
				item := lifecycleCleanupRow{key: bytes.Clone(iter.Key()), raw: bytes.Clone(raw), row: row, drop: drop, changed: changed}
				if !drop {
					item.row.Work = cleaned.Work
				}
				rows = append(rows, item)
			}
			iter.Next()
		}
		if e = iter.Error(); e != nil {
			err = e
			return
		}
		done = !iter.Valid()
	}()
	protection.CleanupScanned(ctx, int64(scanned))
	if err != nil {
		return after, scanned, false, err
	}
	if len(rows) == 0 {
		return next, scanned, done, fence()
	}
	var refs []string
	for _, item := range rows {
		if !item.drop {
			refs = append(refs, item.row.Work.URL, item.row.Work.Source, item.row.Work.Scope)
			refs = append(refs, nativeMetadataURLs(item.row.Work.Extra, item.row.Work.LastError)...)
		}
	}
	err = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if err := fence(); err != nil {
				return err
			}
			return commit()
		})
	}, apply: func(v *spineView, batch *pebble.Batch) error {
		changed := false
		for _, item := range rows {
			raw, e := s.preparedURLValue(v, item.key)
			if e != nil {
				return e
			}
			if !bytes.Equal(raw, item.raw) {
				continue
			}
			if item.drop {
				if e = preparedURLSet(v, batch, item.key, nil); e != nil {
					return e
				}
				for kind, deadline := range terminalIndexDeadlines(item.row) {
					if deadline != 0 {
						if e = batch.Delete(lifecycleIndexKey(kind, deadline, item.row.Work.URL), nil); e != nil {
							return e
						}
					}
				}
			} else {
				encoded, e := json.Marshal(struct {
					Work     Work
					Failed   bool
					Excluded bool
				}{item.row.Work, item.row.Failed, item.row.Excluded})
				if e != nil {
					return e
				}
				sum := sha256.Sum256(encoded)
				item.row.Digest = hex.EncodeToString(sum[:])
				raw, e = json.Marshal(item.row)
				if e != nil {
					return e
				}
				if e = preparedURLSet(v, batch, item.key, raw); e != nil {
					return e
				}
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
	return next, scanned, done, nil
}

func (s *SpineStore) cleanLifecycleMetadata(ctx context.Context, match func(string) bool, remove bool) error {
	cursor := ""
	for {
		next, _, done, err := s.CleanupLifecycle(ctx, cursor, match, remove)
		if err != nil {
			return err
		}
		if done {
			if err := s.cleanLifecycleActivity(ctx, match, remove); err != nil {
				return err
			}
			return s.cleanHTTPOrigins(ctx, match, remove)
		}
		if next <= cursor {
			return errors.New("lifecycle cleanup cursor did not advance")
		}
		cursor = next
	}
}
