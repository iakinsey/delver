package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"io"
	"os"
	"path/filepath"
)

func verifyPayload(raw []byte, match func(string) bool) error {
	if !json.Valid(raw) {
		return nil
	}
	_, changed, e := protection.SanitizeJSON(raw, match)
	if e != nil {
		return e
	}
	if changed {
		return fmt.Errorf("matching queue data remains")
	}
	return nil
}
func (s *fileQueue) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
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
					return fmt.Errorf("unsupported queue file prevents verification")
				}
				e = func() error {
					if privateQueueFile(entry.Name()) {
						s.preparation.Lock()
						defer s.preparation.Unlock()
					}
					s.putLock.Lock()
					defer s.putLock.Unlock()
					raw, x := os.ReadFile(filepath.Join(root, entry.Name()))
					if os.IsNotExist(x) {
						return nil
					}
					if x != nil {
						return x
					}
					if !json.Valid(raw) {
						return fmt.Errorf("invalid queue record prevents verification")
					}
					return verifyPayload(raw, match)
				}()
				if e != nil {
					dir.Close()
					return e
				}
			}
			protection.CleanupScanned(ctx, int64(len(entries)))
			if readErr != nil {
				dir.Close()
				if readErr != io.EOF {
					return readErr
				}
				break
			}
		}
	}
	return nil
}
func (s *crawlQueue) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	var cursor []byte
	for {
		n := 0
		err := s.db.View(func(tx *badger.Txn) error {
			options := badger.DefaultIteratorOptions
			options.PrefetchValues = false
			it := tx.NewIterator(options)
			defer it.Close()
			start := append([]byte{}, cursor...)
			if len(start) > 0 {
				start = append(start, 0)
			}
			for it.Seek(start); it.Valid() && n < 128; it.Next() {
				if e := ctx.Err(); e != nil {
					return e
				}
				cursor = it.Item().KeyCopy(cursor[:0])
				n++
				if e := it.Item().Value(func(raw []byte) error { return verifyPayload(raw, match) }); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		protection.CleanupScanned(ctx, int64(n))
		if n < 128 {
			return nil
		}
	}
}
