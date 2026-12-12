package report

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
)

// Isolated actual-data screen only. Runtime schema/query behavior is unchanged.
// Source must be closed with no WAL: immutable read never ignores a live owner.
func BenchmarkCapturedRecordIndexWidth(b *testing.B) {
	sourcePath, policyPath := os.Getenv("DELVER_CAPTURED_REPORT"), os.Getenv("DELVER_CAPTURED_POLICY")
	if sourcePath == "" || policyPath == "" {
		b.Fatal("closed captured report and current protection policy required")
	}
	if st, err := os.Stat(sourcePath + "-wal"); err == nil && st.Size() > 0 {
		b.Fatal("source must be closed and checkpointed")
	}
	policy, err := protection.Open(policyPath)
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	source, err := sql.Open("sqlite3", "file:"+sourcePath+"?mode=ro&immutable=1")
	if err != nil {
		b.Fatal(err)
	}
	defer source.Close()
	rows, err := source.Query("SELECT payload FROM saved_records ORDER BY id DESC LIMIT 110000")
	if err != nil {
		b.Fatal(err)
	}
	var records []SavedRecord
	for rows.Next() {
		var raw []byte
		var r SavedRecord
		if err := rows.Scan(&raw); err != nil {
			b.Fatal(err)
		}
		clean, err := policy.SanitizePayload(raw)
		if err != nil {
			b.Fatal(err)
		}
		if !bytes.Equal(raw, clean) {
			continue
		}
		if err = json.Unmarshal(raw, &r); err != nil {
			b.Fatal(err)
		}
		if r.Key != "" && r.Host != "" {
			records = append(records, r)
		}
		if len(records) >= 101000 {
			break
		}
	}
	if err := rows.Err(); err != nil {
		b.Fatal(err)
	}
	rows.Close()
	if len(records) < 101000 {
		b.Fatal("requires at least101000 permitted captured metadata records", len(records))
	}
	root := b.TempDir()
	baseline := filepath.Join(root, "baseline.sqlite")
	candidate := filepath.Join(root, "candidate.sqlite")
	store, err := Open(baseline, false)
	if err != nil {
		b.Fatal(err)
	}
	store.SetProtection(policy)
	if err = store.ImportRecords(context.Background(), records[1000:]); err != nil {
		b.Fatal(err)
	}
	if err = store.Close(); err != nil {
		b.Fatal(err)
	}
	copyDB := func(src, dst string) {
		in, err := os.Open(src)
		if err != nil {
			b.Fatal(err)
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			b.Fatal(err)
		}
		_, err = io.Copy(out, in)
		in.Close()
		if err != nil {
			b.Fatal(err)
		}
		if err = out.Sync(); err != nil {
			b.Fatal(err)
		}
		out.Close()
	}
	copyDB(baseline, candidate)
	store, err = Open(candidate, false)
	if err != nil {
		b.Fatal(err)
	}
	if _, err = store.db.Exec(`BEGIN IMMEDIATE;
 DROP INDEX records_time;DROP INDEX records_host_time;DROP INDEX records_status_time;DROP INDEX records_outcome_time;
 CREATE INDEX records_time ON saved_records(ts DESC,id DESC);
 CREATE INDEX records_host_time ON saved_records(host,ts DESC,id DESC);
 CREATE INDEX records_status_time ON saved_records(status,ts DESC,id DESC);
 CREATE INDEX records_outcome_time ON saved_records(outcome,ts DESC,id DESC);
 COMMIT;`); err != nil {
		b.Fatal(err)
	}
	if err = store.Close(); err != nil {
		b.Fatal(err)
	}
	// Record logical index payload, not file shrinkage (freelist pages are kept).
	for _, p := range []string{baseline, candidate} {
		db, err := sql.Open("sqlite3", "file:"+p+"?mode=ro&immutable=1")
		if err != nil {
			b.Fatal(err)
		}
		var pages, free int64
		db.QueryRow("pragma page_count").Scan(&pages)
		db.QueryRow("pragma freelist_count").Scan(&free)
		db.Close()
		b.Logf("fixture=%s pages=%d freelist=%d", filepath.Base(p), pages, free)
	}
	ioBytes := func() int64 {
		raw, _ := os.ReadFile("/proc/self/io")
		for _, line := range strings.Split(string(raw), "\n") {
			var n int64
			if _, err := fmt.Sscanf(line, "write_bytes: %d", &n); err == nil {
				return n
			}
		}
		return 0
	}
	for pair := 0; pair < 5; pair++ {
		for _, mode := range []string{"baseline", "candidate", "unchanged-control"} {
			b.Run(fmt.Sprintf("pair%d/%s", pair, mode), func(b *testing.B) {
				b.StopTimer()
				path := filepath.Join(b.TempDir(), "working.sqlite")
				template := baseline
				if mode == "candidate" {
					template = candidate
				}
				copyDB(template, path)
				s, err := Open(path, false)
				if err != nil {
					b.Fatal(err)
				}
				defer s.Close()
				s.SetProtection(policy)
				work := append([]SavedRecord(nil), records[:1000]...)
				for i := range work {
					h := sha256.Sum256([]byte(fmt.Sprintf("index-screen/%d/%s", i, work[i].Key)))
					work[i].Key = hex.EncodeToString(h[:])
				}
				var synchronous int
				if err = s.db.QueryRow("pragma synchronous").Scan(&synchronous); err != nil || synchronous != 2 {
					b.Fatal("FULL durability required", synchronous, err)
				}
				// A measured pass writes each page's metadata in its ordinary synchronous
				// transaction. Both treatments receive identical keys, fields and order.
				before := ioBytes()

				b.ReportAllocs()
				b.ResetTimer()
				b.StartTimer()
				for n := 0; n < b.N; n++ {
					for _, r := range work {
						if n > 0 {
							h := sha256.Sum256([]byte(fmt.Sprintf("iteration/%d/%s", n, r.Key)))
							r.Key = hex.EncodeToString(h[:])
						}
						if err := s.ImportRecords(context.Background(), []SavedRecord{r}); err != nil {
							b.Fatal(err)
						}
					}
				}
				if _, err := s.CheckpointWAL(context.Background()); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				elapsed := b.Elapsed()
				written := ioBytes() - before
				var count int
				if err = s.db.QueryRow("SELECT count(*)FROM saved_records").Scan(&count); err != nil || count != 100000+1000*b.N {
					b.Fatal("record loss or duplicate", count, err)
				}
				b.ReportMetric(float64(len(work)*b.N)/elapsed.Seconds(), "records/s")
				b.ReportMetric(float64(written)/float64(len(work)*b.N), "write-bytes/record")
			})
		}
	}
}
