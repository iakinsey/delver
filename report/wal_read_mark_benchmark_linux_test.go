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
	"syscall"
	"testing"

	"github.com/iakinsey/delver/protection"
)

// Actual metadata, identical FULL commits/cadence. This isolates checkpoint
// mechanics; it is not a full-graph, fetch-throughput or production claim.
func BenchmarkCapturedCheckpointReadMark(b *testing.B) {
	sourcePath, policyPath := os.Getenv("DELVER_CAPTURED_REPORT"), os.Getenv("DELVER_CAPTURED_POLICY")
	if sourcePath == "" || policyPath == "" {
		b.Fatal("closed report/current policy required")
	}
	if st, err := os.Stat(sourcePath + "-wal"); err == nil && st.Size() > 0 {
		b.Fatal("source must be closed/checkpointed")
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
	rows, err := source.Query("SELECT payload FROM saved_records ORDER BY id DESC LIMIT 12000")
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
		if len(records) >= 10256 {
			break
		}
	}
	if err := rows.Err(); err != nil {
		b.Fatal(err)
	}
	rows.Close()
	if len(records) < 10256 {
		b.Fatal("requires10256 permitted captured metadata records", len(records))
	}
	template := filepath.Join(b.TempDir(), "template.sqlite")
	seed, err := OpenForMaintenance(template, false)
	if err != nil {
		b.Fatal(err)
	}
	seed.SetProtection(policy)
	if err = seed.ImportRecords(context.Background(), records[256:]); err != nil {
		b.Fatal(err)
	}
	if err = seed.Close(); err != nil {
		b.Fatal(err)
	}
	cpu := func() float64 {
		var r syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_SELF, &r); err != nil {
			b.Fatal(err)
		}
		return float64(r.Utime.Sec+r.Stime.Sec) + float64(r.Utime.Usec+r.Stime.Usec)/1e6
	}
	written := func() int64 {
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
		for _, mode := range []string{"baseline", "read-mark", "unchanged-control"} {
			b.Run(fmt.Sprintf("pair%d/%s", pair, mode), func(b *testing.B) {
				b.StopTimer()
				path := filepath.Join(b.TempDir(), "working.sqlite")
				in, err := os.Open(template)
				if err != nil {
					b.Fatal(err)
				}
				out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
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
				s, err := OpenForMaintenance(path, false)
				if err != nil {
					b.Fatal(err)
				}
				defer s.Close()
				s.SetProtection(policy)
				p := &walReadMarkPrototype{maxFrames: (8 << 20) / (4096 + 24)}
				defer p.close()
				work := append([]SavedRecord(nil), records[:256]...)
				for i := range work {
					h := sha256.Sum256([]byte(fmt.Sprintf("checkpoint-screen/%d/%s", i, work[i].Key)))
					work[i].Key = hex.EncodeToString(h[:])
				}
				beforeCPU, beforeWrite := cpu(), written()
				peakWal := int64(0)
				full, partial := 0, 0
				b.ReportAllocs()
				b.ResetTimer()
				b.StartTimer()
				for n := 0; n < b.N; n++ {
					for i, r := range work {
						if n > 0 {
							h := sha256.Sum256([]byte(fmt.Sprintf("iteration/%d/%s", n, r.Key)))
							r.Key = hex.EncodeToString(h[:])
						}
						if err := s.ImportRecords(context.Background(), []SavedRecord{r}); err != nil {
							b.Fatal(err)
						}
						if (i+1)%8 == 0 {
							var result WALCheckpoint
							var err error
							if mode == "read-mark" {
								result, err = p.pass(context.Background(), s)
							} else {
								result, err = s.CheckpointWAL(context.Background())
							}
							if err != nil {
								b.Fatal(err)
							}
							if result.Busy != 0 {
								b.Fatal("unexpected competing checkpoint", result)
							}
							if result.Frames > 0 && result.Frames == result.Applied {
								full++
							} else if result.Applied > 0 {
								partial++
							}
							if st, err := os.Stat(path + "-wal"); err == nil {
								peakWal = max(peakWal, st.Size())
							}
							if peakWal > 16<<20 {
								b.Fatal("WAL guard exceeded", peakWal)
							}
						}
					}
				}
				if err := p.close(); err != nil {
					b.Fatal(err)
				}
				end, err := s.CheckpointWAL(context.Background())
				if err != nil || end.Applied != end.Frames {
					b.Fatal("final debt not drained", end, err)
				}
				b.StopTimer()
				elapsed := b.Elapsed()
				costCPU, writeBytes := cpu()-beforeCPU, written()-beforeWrite
				var count, synchronous int
				if err = s.db.QueryRow("SELECT count(*)FROM saved_records").Scan(&count); err != nil || count != 10000+256*b.N {
					b.Fatal("loss/duplicate", count, err)
				}
				if err = s.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil || synchronous != 2 {
					b.Fatal("FULL durability changed", synchronous, err)
				}
				b.ReportMetric(float64(256*b.N)/elapsed.Seconds(), "records/s")
				b.ReportMetric(costCPU*1e6/float64(256*b.N), "cpu-us/record")
				b.ReportMetric(float64(writeBytes)/float64(256*b.N), "write-bytes/record")
				b.ReportMetric(float64(peakWal), "peak-WAL-bytes")
				b.ReportMetric(float64(full), "full-checkpoints")
				b.ReportMetric(float64(partial), "partial-checkpoints")
			})
		}
	}
}
