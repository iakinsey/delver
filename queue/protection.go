package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"io"
	"os"
	"path/filepath"
)

func payloadMatches(m types.Message, match func(string) bool) bool {
	for _, u := range protection.PayloadURLs(m.Message) {
		if match(u) {
			return true
		}
	}
	return false
}
func cleanupObjectReferences(ctx context.Context, raw []byte, match func(string) bool) error {
	var value interface{}
	if e := json.Unmarshal(raw, &value); e != nil {
		return e
	}
	keys := []string{}
	var walk func(interface{})
	walk = func(v interface{}) {
		switch x := v.(type) {
		case []interface{}:
			for _, child := range x {
				walk(child)
			}
		case map[string]interface{}:
			uri, _ := x["uri"].(string)
			effective, _ := x["effective_uri"].(string)
			key, _ := x["store_key"].(string)
			if key != "" && (uri != "" && match(uri) || effective != "" && match(effective)) {
				keys = append(keys, key)
			}
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(value)
	return protection.CleanupObjects(ctx, keys)
}
func (s *fileQueue) PurgeMatching(ctx context.Context, match func(string) bool) error {
	for _, root := range []string{s.path, s.dlqPath} {
		if root == "" {
			continue
		}
		dir, e := os.Open(root)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		for {
			entries, readErr := dir.ReadDir(128)
			for _, entry := range entries {
				if e = ctx.Err(); e != nil {
					dir.Close()
					return e
				}
				if entry.IsDir() || entry.Name() == ".lock" {
					continue
				}
				if entry.Type()&os.ModeType != 0 {
					dir.Close()
					return fmt.Errorf("unsupported queue file prevents cleanup")
				}
				e = func() error {
					if privateQueueFile(entry.Name()) {
						s.preparation.Lock()
						defer s.preparation.Unlock()
					}
					s.putLock.Lock()
					defer s.putLock.Unlock()
					defer s.invalidateCandidatesLocked()
					path := filepath.Join(root, entry.Name())
					raw, e := os.ReadFile(path)
					if os.IsNotExist(e) {
						return nil
					}
					if e != nil {
						return e
					}
					if !json.Valid(raw) {
						return fmt.Errorf("invalid queue record prevents cleanup")
					}
					if e = cleanupObjectReferences(ctx, raw, match); e != nil {
						return e
					}
					var m types.Message
					own := json.Unmarshal(raw, &m) == nil && payloadMatches(m, match)
					if e = protection.RewriteJSONFile(ctx, path, match); e != nil && !os.IsNotExist(e) {
						return e
					}
					if own {
						if e = os.Remove(path + ".outputs"); e != nil && !os.IsNotExist(e) {
							return e
						}
					}
					return nil
				}()
				if e != nil {
					dir.Close()
					return e
				}
			}
			protection.CleanupScanned(ctx, int64(len(entries)))
			if readErr != nil {
				if readErr != io.EOF {
					dir.Close()
					return readErr
				}
				break
			}
		}
		if e = dir.Sync(); e != nil {
			dir.Close()
			return e
		}
		dir.Close()
	}
	return nil
}
func (s *crawlQueue) PurgeMatching(ctx context.Context, match func(string) bool) error {
	cursor := []byte(nil)
	for {
		if e := ctx.Err(); e != nil {
			return e
		}
		last, count, clean, finished, err := s.cleanPurgeBatch(ctx, cursor, match)
		if err != nil {
			return err
		}
		if clean {
			cursor = last
			protection.CleanupScanned(ctx, int64(count))
			if finished {
				return nil
			}
			continue
		}
		count = 0
		last = cursor
		e := s.update(ctx, func(tx *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			it := tx.NewIterator(opts)
			defer it.Close()
			start := cursor
			if len(start) > 0 {
				start = append(append([]byte{}, cursor...), 0)
			}
			for it.Seek(start); it.Valid() && count < 128; it.Next() {
				key := it.Item().KeyCopy(nil)
				last = key
				count++
				var record crawlRecord
				var value []byte
				if e := it.Item().Value(func(b []byte) error { value = append([]byte{}, b...); return nil }); e != nil {
					return e
				}
				if !json.Valid(value) {
					continue
				}
				if e := cleanupObjectReferences(ctx, value, match); e != nil {
					return e
				}
				own := json.Unmarshal(value, &record) == nil && record.Message.ID != "" && payloadMatches(record.Message, match)
				if !own {
					clean, changed, e := protection.SanitizeJSON(value, match)
					if e != nil {
						return e
					}
					if changed {
						if clean == nil {
							if e = tx.Delete(key); e != nil {
								return e
							}
							if s.accountChanges != nil {
								s.accountChanges[string(key)] = nil
							}
						} else if e = tx.Set(key, clean); e != nil {
							return e
						}
					}
					continue
				}
				// The receipt may sort beyond this bounded scan batch. Delete its
				// referenced objects before removing it with the owning request.
				if outputs, err := tx.Get(append([]byte("outputs\x00"), key...)); err == nil {
					if err = outputs.Value(func(raw []byte) error { return cleanupObjectReferences(ctx, raw, match) }); err != nil {
						return err
					}
				} else if err != badger.ErrKeyNotFound {
					return err
				}
				if _, e := tx.Get([]byte("active_ready\x00" + s.params.CrawlID)); e == nil {
					if e := s.adjustCount(tx, record.State, -1); e != nil {
						return e
					}
				} else if e != badger.ErrKeyNotFound {
					return e
				}
				for _, k := range [][]byte{key, s.pendingKey(key), append([]byte("active\x00"), key...), append([]byte("outputs\x00"), key...)} {
					if e := tx.Delete(k); e != nil {
						return e
					}
				}
				if s.accountChanges != nil {
					s.accountChanges[string(key)] = nil
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
		cursor = last
		protection.CleanupScanned(ctx, int64(count))
		if count < 128 {
			return nil
		}
	}
}
