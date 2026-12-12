package frontiercodec

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/iakinsey/delver/trap"
)

func capturedFamilyCPU(b *testing.B) float64 {
	var r syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &r); err != nil {
		b.Fatal(err)
	}
	return float64(r.Utime.Sec+r.Stime.Sec) + float64(r.Utime.Usec+r.Stime.Usec)/1e6
}

type countedFamilyWrites struct {
	Engine
	written uint64
}

func (e *countedFamilyWrites) Commit(ctx context.Context, changes []Mutation) error {
	err := e.Engine.Commit(ctx, changes)
	if err == nil {
		for _, change := range changes {
			e.written += uint64(len(change.Key) + len(change.Value))
		}
	}
	return err
}

func BenchmarkCapturedFamilyPartsUpdates(b *testing.B) {
	f, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_FAMILIES"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	var families []struct {
		Key   string
		Value json.RawMessage
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	for scanner.Scan() {
		var row struct {
			Key   string
			Value json.RawMessage
		}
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
	m, err := NewManifest(os.Getenv("DELVER_FRONTIERLAB_ENGINE"), strings.Repeat("a", 64), 4, 64<<20)
	if err != nil {
		b.Fatal(err)
	}
	l, err := Create(filepath.Join(b.TempDir(), "db"), m)
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()
	digests := make([]string, len(families))
	writes := make([]*countedFamilyWrites, len(l.shards))
	for i, s := range l.shards {
		writes[i] = &countedFamilyWrites{Engine: s.engine}
		s.engine = writes[i]
	}
	ctx := context.Background()
	for i, row := range families {
		var family trap.Family
		if err = json.Unmarshal(row.Value, &family); err != nil {
			b.Fatal(err)
		}
		owner, _ := m.RouteFamily(row.Key)
		err = l.WithOwner(owner, func(e Engine) error {
			var err error
			digests[i], err = (FamilyParts{e}).ApplyTrap(ctx, row.Key, family, "", "initial")
			if err != nil {
				return err
			}
			loaded, _, err := (FamilyParts{e}).LoadTrap(ctx, row.Key)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(family, loaded) {
				return fmt.Errorf("captured family typed round trip changed evidence")
			}
			raw, _, err := (FamilyParts{e}).Load(ctx, row.Key)
			if err != nil {
				return err
			}
			if !equalFamilyJSON(row.Value, raw) {
				return fmt.Errorf("captured family generic export changed evidence")
			}
			return err
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	for _, e := range writes {
		e.written = 0
	}
	var next sync.Mutex
	var sequence uint64
	timings := make([]int64, min(b.N, 100000))
	b.SetParallelism(8)
	cpuBefore := capturedFamilyCPU(b)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			started := time.Now()
			next.Lock()
			step := sequence
			sequence++
			next.Unlock()
			index := int(step % uint64(len(families)))
			row := families[index]
			owner, _ := m.RouteFamily(row.Key)
			err := l.WithOwner(owner, func(e Engine) error {
				parts := FamilyParts{e}
				family, _, err := parts.LoadTrap(ctx, row.Key)
				if err != nil {
					return err
				}
				// Measurement-only mutation: same fields/values as the compact
				// control. This does not run or alter detector classification.
				if len(family.Observations) == 0 {
					return fmt.Errorf("captured family lacks observations")
				}
				variant := step / uint64(len(families)) % 2
				family.Observations[len(family.Observations)-1].Novelty = float64(variant+1) / 10
				digests[index], err = parts.ApplyTrap(ctx, row.Key, family, digests[index], fmt.Sprintf("observation-%d", step))
				return err
			})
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
	var written uint64
	for _, e := range writes {
		written += e.written
	}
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
		raw, err := json.Marshal(map[string]interface{}{"scope": "typed-family parts update only", "latencies_ns_sorted": timings, "families": len(families), "engine": m.Engine, "shards": len(m.Owners), "logical_bytes_written": written})
		if err != nil {
			b.Fatal(err)
		}
		if err = os.WriteFile(output, raw, 0600); err != nil {
			b.Fatal(err)
		}
	}
}
