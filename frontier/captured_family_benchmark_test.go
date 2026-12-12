package frontier

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
)

func capturedFamilyCPU(b *testing.B) float64 {
	var r syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &r); err != nil {
		b.Fatal(err)
	}
	return float64(r.Utime.Sec+r.Stime.Sec) + float64(r.Utime.Usec+r.Stime.Usec)/1e6
}

// This isolates current compact family read/update/commit cost using protected
// owner-exported evidence. It is not detector calibration or HTML throughput.
func BenchmarkCapturedCompactFamilyUpdates(b *testing.B) {
	f, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_FAMILIES"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	var families []ReplayFamilyRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	for scanner.Scan() {
		var row ReplayFamilyRecord
		if err = json.Unmarshal(scanner.Bytes(), &row); err != nil {
			b.Fatal(err)
		}
		families = append(families, row)
	}
	if err = scanner.Err(); err != nil {
		b.Fatal(err)
	}
	if len(families) == 0 || len(families) > 32 {
		b.Fatal("1–32 protected captured families required")
	}
	db, err := badger.Open(frontierOptions(filepath.Join(b.TempDir(), "db"), 64))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	for _, row := range families {
		var family TrapFamily
		if err = json.Unmarshal(row.Value, &family); err != nil {
			b.Fatal(err)
		}
		if len(family.Observations) == 0 {
			b.Fatal("captured family lacks observations")
		}
		encoded, err := encodeCompactTrapFamily(family)
		if err != nil {
			b.Fatal(err)
		}
		if err = db.Update(func(tx *badger.Txn) error { return tx.Set([]byte(row.Key), encoded) }); err != nil {
			b.Fatal(err)
		}
		if err = db.View(func(tx *badger.Txn) error {
			var loaded TrapFamily
			if err := read(tx, row.Key, &loaded); err != nil {
				return err
			}
			if !reflect.DeepEqual(family, loaded) {
				b.Fatal("captured compact-family round trip changed evidence")
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	var owner sync.Mutex
	var sequence uint64
	var written uint64
	timings := make([]int64, min(b.N, 100000))
	b.SetParallelism(8)
	cpuBefore := capturedFamilyCPU(b)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			started := time.Now()
			owner.Lock()
			step := sequence
			key := families[sequence%uint64(len(families))].Key
			variant := sequence / uint64(len(families)) % 2
			sequence++
			err := db.Update(func(tx *badger.Txn) error {
				var family TrapFamily
				if err := read(tx, key, &family); err != nil {
					return err
				}
				family.Observations[len(family.Observations)-1].Novelty = float64(variant+1) / 10
				encoded, err := encodeCompactTrapFamily(family)
				if err != nil {
					return err
				}
				written += uint64(len(encoded) + len(key))
				return tx.Set([]byte(key), encoded)
			})
			owner.Unlock()
			if step < uint64(len(timings)) {
				timings[step] = time.Since(started).Nanoseconds()
			}
			if err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	b.ReportMetric((capturedFamilyCPU(b)-cpuBefore)/float64(b.N), "cpu-s/update")
	b.ReportMetric(float64(written)/float64(b.N), "logical-written-B/update")
	b.ReportMetric(float64(len(families)), "captured_families")
	sort.Slice(timings, func(i, j int) bool { return timings[i] < timings[j] })
	for name, q := range map[string]float64{"p50": .5, "p95": .95, "p99": .99, "max": 1} {
		b.ReportMetric(float64(timings[int(float64(len(timings)-1)*q)])/1e6, name+"-ms")
	}
	if output := os.Getenv("DELVER_FRONTIERLAB_LATENCIES"); output != "" {
		if !filepath.IsAbs(output) {
			b.Fatal("absolute private latency artifact required")
		}
		raw, err := json.Marshal(map[string]interface{}{"scope": "compact-family update only", "latencies_ns_sorted": timings, "families": len(families), "logical_bytes_written": written})
		if err != nil {
			b.Fatal(err)
		}
		if err = os.WriteFile(output, raw, 0600); err != nil {
			b.Fatal(err)
		}
	}
}
