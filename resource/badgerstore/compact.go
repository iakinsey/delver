package badgerstore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"hash"
	"os"
	"path/filepath"
	"strings"
)

func Digest(ctx context.Context, db *badger.DB) (string, error) {
	h := sha256.New()
	e := db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			item := it.Item()
			digestPart(h, item.Key())
			var attrs [9]byte
			binary.BigEndian.PutUint64(attrs[:8], item.ExpiresAt())
			attrs[8] = item.UserMeta()
			digestPart(h, attrs[:])
			if e := item.Value(func(raw []byte) error { digestPart(h, raw); return nil }); e != nil {
				return e
			}
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil)), e
}

// CompactCopy exports the latest logical state into a new isolated database.
// It preserves keys, exact values, user metadata and absolute expirations, and
// intentionally omits superseded physical versions. It never replaces source.
func CompactCopy(ctx context.Context, db *badger.DB, destination string) (before, after string, err error) {
	source, e := filepath.Abs(db.Opts().Dir)
	if e != nil {
		return "", "", e
	}
	targetPath, e := filepath.Abs(destination)
	if e != nil {
		return "", "", e
	}
	for _, path := range []string{source, targetPath} {
		for current := path; current != filepath.Dir(current); current = filepath.Dir(current) {
			info, err := os.Lstat(current)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return "", "", err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", "", fmt.Errorf("symlink ancestors unsupported for compact copy")
			}
		}
	}
	for _, pair := range [][2]string{{source, targetPath}, {targetPath, source}} {
		rel, e := filepath.Rel(pair[0], pair[1])
		if e == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return "", "", fmt.Errorf("compacted copy must be outside source and its ancestors")
		}
	}
	if info, e := os.Lstat(targetPath); e == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
		return "", "", fmt.Errorf("new isolated destination required")
	}
	if entries, e := os.ReadDir(targetPath); e == nil && len(entries) > 0 {
		return "", "", fmt.Errorf("destination must be empty")
	}
	if e = os.MkdirAll(targetPath, 0700); e != nil {
		return "", "", e
	}
	target, e := badger.OpenManaged(db.Opts().WithDir(targetPath).WithValueDir(targetPath).WithReadOnly(false))
	if e != nil {
		return "", "", e
	}
	closed := false
	defer func() {
		if !closed {
			target.Close()
		}
		if err != nil {
			os.RemoveAll(targetPath)
		}
	}()
	h := sha256.New()
	var timestamp uint64
	err = db.View(func(tx *badger.Txn) error {
		timestamp = tx.ReadTs()
		batch := target.NewWriteBatchAt(timestamp)
		defer batch.Cancel()
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			item := it.Item()
			key := item.KeyCopy(nil)
			value, e := item.ValueCopy(nil)
			if e != nil {
				return e
			}
			digestPart(h, key)
			var attrs [9]byte
			binary.BigEndian.PutUint64(attrs[:8], item.ExpiresAt())
			attrs[8] = item.UserMeta()
			digestPart(h, attrs[:])
			digestPart(h, value)
			entry := badger.NewEntry(key, value).WithMeta(item.UserMeta())
			entry.ExpiresAt = item.ExpiresAt()
			if e = batch.SetEntry(entry); e != nil {
				return e
			}
		}
		return batch.Flush()
	})
	if err != nil {
		return "", "", err
	}
	before = hex.EncodeToString(h.Sum(nil))
	if err = target.Close(); err != nil {
		return before, "", err
	}
	closed = true
	verify, e := badger.Open(db.Opts().WithDir(targetPath).WithValueDir(targetPath).WithReadOnly(false).WithReadOnly(true))
	if e != nil {
		return before, "", e
	}
	after, e = Digest(ctx, verify)
	closeErr := verify.Close()
	if e != nil {
		return before, after, e
	}
	if closeErr != nil {
		return before, after, closeErr
	}
	if before != after {
		return before, after, fmt.Errorf("compacted state differs (including possible concurrent expiry); original retained")
	}
	return before, after, nil
}

func digestPart(h hash.Hash, raw []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(raw)))
	h.Write(length[:])
	h.Write(raw)
}
