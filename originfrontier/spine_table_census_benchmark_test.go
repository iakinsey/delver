package originfrontier

import (
	"os"
	"testing"

	"github.com/cockroachdb/pebble/v2"
)

// Metadata-only preflight for supported compaction. Never print key boundaries.
func BenchmarkNativeCapturedTableCensus(b *testing.B) {
	path := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT")
	if path == "" {
		b.Fatal("closed isolated layout required")
	}
	layout, err := ReadLayout(path)
	if err != nil {
		b.Fatal(err)
	}
	for node, shard := range layout.Shards {
		db, err := pebble.Open(shard.Path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true, CacheSize: 1 << 20})
		if err != nil {
			b.Fatal(err)
		}
		tables, err := db.SSTables(pebble.WithProperties())
		if err != nil {
			db.Close()
			b.Fatal(err)
		}
		var largest, total uint64
		filtered, unfiltered := 0, 0
		for _, level := range tables {
			for _, table := range level {
				total += table.Size
				largest = max(largest, table.Size)
				if table.Properties.FilterPolicyName == "" {
					unfiltered++
				} else {
					filtered++
				}
			}
		}
		b.Logf("shard=%d table_bytes=%d max_table_bytes=%d filtered=%d unfiltered=%d", node, total, largest, filtered, unfiltered)
		for _, prefix := range []byte{'U', 'Z', 'j'} {
			overlaps, err := db.SSTables(pebble.WithKeyRangeFilter([]byte{prefix}, []byte{prefix + 1}))
			if err != nil {
				db.Close()
				b.Fatal(err)
			}
			var size uint64
			count := 0
			for _, level := range overlaps {
				for _, table := range level {
					size += table.Size
					count++
				}
			}
			b.Logf("shard=%d namespace=%02x overlapping_tables=%d overlapping_bytes=%d", node, prefix, count, size)
		}
		if err = db.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
