package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
)

func capturedLogicalDigest(db *pebble.DB) (string, uint64, []byte, []byte, error) {
	it, err := db.NewIter(nil)
	if err != nil {
		return "", 0, nil, nil, err
	}
	defer it.Close()
	h := sha256.New()
	var count uint64
	var first, last []byte
	var size [8]byte
	for it.First(); it.Valid(); it.Next() {
		key, value := it.Key(), it.Value()
		if count == 0 {
			first = bytes.Clone(key)
		}
		last = append(last[:0], key...)
		count++
		for _, raw := range [][]byte{key, value} {
			binary.BigEndian.PutUint64(size[:], uint64(len(raw)))
			h.Write(size[:])
			h.Write(raw)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), count, first, last, it.Error()
}

// Explicit, isolated, offline conversion of physical tables only. All live
// key/value pairs, including owner fences and replay identities, must hash
// identically. Pebble owns every rewrite and obsolete-file deletion.
func BenchmarkNativeCapturedFilterRewrite(b *testing.B) {
	if os.Getenv("DELVER_NATIVE_FILTER_REWRITE") != "isolated-filter-rewrite" {
		b.Fatal("explicit isolated filter rewrite required")
	}
	path := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT")
	if path == "" {
		b.Fatal("closed isolated layout required")
	}
	layout, err := ReadLayout(path)
	if err != nil {
		b.Fatal(err)
	}
	for node, shard := range layout.Shards {
		resolved, err := filepath.EvalSymlinks(shard.Path)
		if err != nil {
			b.Fatal(err)
		}
		if !strings.HasPrefix(resolved, "/var/lib/delver-experiments/") {
			b.Fatal("experiment storage required")
		}
		budget := int64(layout.CacheMiB/len(layout.Shards)) << 20
		db, err := pebble.Open(resolved, &pebble.Options{CacheSize: budget * 3 / 4, MemTableSize: uint64(budget / 4), MemTableStopWritesThreshold: 2, CompactionConcurrencyRange: func() (int, int) { return 1, 1 }, Levels: [7]pebble.LevelOptions{{FilterPolicy: bloom.FilterPolicy(10)}}})
		if err != nil {
			b.Fatal(err)
		}
		func() {
			defer db.Close()
			var fs syscall.Statfs_t
			if err = syscall.Statfs(resolved, &fs); err != nil {
				b.Fatal(err)
			}
			free := uint64(fs.Bavail) * uint64(fs.Bsize)
			size := db.Metrics().DiskSpaceUsage()
			// Even a full-shard output must fit without relying on early reclamation.
			if size < 0 || free < uint64(size)+(512<<20) {
				b.Fatal("insufficient full-shard rewrite headroom", node, size, free)
			}
			before, count, first, last, err := capturedLogicalDigest(db)
			if err != nil || count == 0 {
				b.Fatal(count, err)
			}
			b.Logf("shard=%d before_count=%d before_sha256=%s disk_bytes=%d free_bytes=%d", node, count, before, size, free)
			at := time.Now()
			if err = rewriteCapturedTableFilters(db, first, last); err != nil {
				b.Fatal(err)
			}
			b.Logf("shard=%d compaction_seconds=%.6f", node, time.Since(at).Seconds())
			after, n, _, _, err := capturedLogicalDigest(db)
			if err != nil || n != count || after != before {
				b.Fatal("logical state changed", node, count, n, before, after, err)
			}
			tables, err := db.SSTables(pebble.WithProperties())
			if err != nil {
				b.Fatal(err)
			}
			filtered, unfiltered := 0, 0
			for _, level := range tables {
				for _, table := range level {
					if table.Properties.FilterPolicyName == "rocksdb.BuiltinBloomFilter" {
						filtered++
					} else {
						unfiltered++
					}
				}
			}
			if unfiltered != 0 || filtered == 0 {
				b.Fatal("incomplete filter rewrite", node, filtered, unfiltered)
			}
			b.Logf("shard=%d verified_count=%d verified_sha256=%s filtered_tables=%d after_disk_bytes=%d", node, n, after, filtered, db.Metrics().DiskSpaceUsage())
		}()
	}
}

// Recommit identical endpoint values to supply an L0 span. Otherwise a fully
// compacted bottom level may be a legal no-op for Compact. Every semantic
// key/value remains unchanged, including through a crash before compaction.
func rewriteCapturedTableFilters(db *pebble.DB, first, last []byte) error {
	batch := db.NewBatch()
	defer batch.Close()
	for _, key := range [][]byte{first, last} {
		raw, closer, err := db.Get(key)
		if err != nil {
			return err
		}
		err = batch.Set(key, raw, nil)
		closer.Close()
		if err != nil {
			return err
		}
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return err
	}
	if err := db.Flush(); err != nil {
		return err
	}
	return db.Compact(context.Background(), first, append(bytes.Clone(last), 0), false)
}
