package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
)

type evidenceGeometryProof struct {
	Records int64  `json:"records"`
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
}

func hashEvidenceField(h hash.Hash, raw []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(raw)))
	h.Write(n[:])
	h.Write(raw)
}
func evidenceGeometryHash(ctx context.Context, db *badger.DB) (evidenceGeometryProof, error) {
	var proof evidenceGeometryProof
	h := sha256.New()
	err := db.View(func(tx *badger.Txn) error {
		options := badger.DefaultIteratorOptions
		options.PrefetchValues = false
		it := tx.NewIterator(options)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			item := it.Item()
			key := item.KeyCopy(nil)
			value, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}
			hashEvidenceField(h, key)
			hashEvidenceField(h, value)
			var expiry [8]byte
			binary.BigEndian.PutUint64(expiry[:], item.ExpiresAt())
			h.Write(expiry[:])
			h.Write([]byte{item.UserMeta()})
			proof.Records++
			proof.Bytes += int64(len(key) + len(value))
		}
		return nil
	})
	proof.SHA256 = hex.EncodeToString(h.Sum(nil))
	return proof, err
}

// This opt-in benchmark opens only a CLOSED isolated metadata fixture. Ordinary
// go test never runs it. Missing captured inputs fail; no live URL is contacted.
// Prepare with DELVER_EVIDENCE_GEOMETRY_PREPARE=1, then repeat normal opens/closes.
func BenchmarkCapturedEvidenceGeometry(b *testing.B) {
	path, err := filepath.EvalSymlinks(os.Getenv("DELVER_EVIDENCE_GEOMETRY_ROOT"))
	if err != nil {
		b.Fatal("closed captured evidence fixture required:", err)
	}
	if !strings.HasPrefix(path, "/var/lib/delver-experiments/") {
		b.Fatal("refusing non-experimental storage")
	}
	target, err := strconv.ParseInt(os.Getenv("DELVER_EVIDENCE_GEOMETRY_TABLE_BYTES"), 10, 64)
	if err != nil || target < 512<<10 || target > 4<<20 {
		b.Fatal("table target must be 524288–4194304 bytes")
	}
	prepare := os.Getenv("DELVER_EVIDENCE_GEOMETRY_PREPARE") == "1"
	b.StopTimer()
	for i := 0; i < b.N; i++ {
		opts := frontierOptions(path, 32)
		opts.BaseTableSize = target
		openStart := time.Now()
		db, err := badger.Open(opts)
		if err != nil {
			b.Fatal(err)
		}
		openTime := time.Since(openStart)
		var before, after evidenceGeometryProof
		var compactTime time.Duration
		if prepare {
			before, err = evidenceGeometryHash(context.Background(), db)
			if err != nil {
				db.Close()
				b.Fatal(err)
			}
			start := time.Now()
			err = db.Flatten(2)
			compactTime = time.Since(start)
			if err != nil {
				db.Close()
				b.Fatal(err)
			}
			after, err = evidenceGeometryHash(context.Background(), db)
			if err != nil || before != after {
				db.Close()
				b.Fatal("compaction changed logical evidence", before, after, err)
			}
		}
		files, err := filepath.Glob(filepath.Join(path, "*.sst"))
		if err != nil {
			db.Close()
			b.Fatal(err)
		}
		runtime.GC()
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		b.StartTimer()
		start := time.Now()
		err = db.Close()
		closeTime := time.Since(start)
		b.StopTimer()
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(closeTime.Nanoseconds()), "close-ns/op")
		b.ReportMetric(float64(openTime.Nanoseconds()), "open-ns/op")
		b.ReportMetric(float64(len(files)), "sst-files")
		b.ReportMetric(float64(memory.HeapAlloc), "live-heap-bytes")
		record := map[string]interface{}{"table_bytes": target, "open_ms": float64(openTime) / float64(time.Millisecond), "close_ms": float64(closeTime) / float64(time.Millisecond), "sst_files": len(files), "live_heap_bytes": memory.HeapAlloc, "compacted": prepare, "compaction_ms": float64(compactTime) / float64(time.Millisecond), "before": before, "after": after}
		raw, _ := json.Marshal(record)
		fmt.Fprintln(os.Stderr, string(raw))
	}
}
