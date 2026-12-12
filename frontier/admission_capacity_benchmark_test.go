package frontier

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
)

func BenchmarkMixedCapacityAdmission(b *testing.B)       { benchmarkMixedCapacityAdmission(b, false) }
func BenchmarkOriginMixedCapacityAdmission(b *testing.B) { benchmarkMixedCapacityAdmission(b, true) }

func benchmarkMixedCapacityAdmission(b *testing.B, origin bool) {
	for _, better := range []bool{false, true} {
		name := "duplicates"
		if better {
			name = "better_paths"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			var elapsed time.Duration
			var commits uint64
			var cpu int64
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				p := repetition.Default()
				s, err := OpenStore(StoreParams{Path: b.TempDir(), RepeatedPages: &p, MaxPending: 4096, MaxPendingPerOrigin: 1})
				if err != nil {
					b.Fatal(err)
				}
				ctx := context.Background()
				if err := s.Admit(ctx, message.FetcherRequest{URI: "http://full.test/old"}); err != nil {
					b.Fatal(err)
				}
				rows := []message.FetcherRequest{{URI: "http://full.test/new"}}
				for n := 0; n < 127; n++ {
					r := message.FetcherRequest{URI: fmt.Sprintf("http://known-%03d.test/page", n), Depth: 5}
					if err := s.Admit(ctx, r); err != nil {
						b.Fatal(err)
					}
					if better {
						r.Depth = 1
					}
					rows = append(rows, r)
				}
				if err := s.StageDiscovery(ctx, "capacity", rows); err != nil {
					b.Fatal(err)
				}
				if origin {
					activateOriginFixture(b, s)
				}
				version := admissionVersion(s)
				started, cpuStart := time.Now(), frontierBenchmarkCPU()
				b.StartTimer()
				n, err := s.DrainDiscovery(ctx, 128)
				b.StopTimer()
				elapsed += time.Since(started)
				cpu += frontierBenchmarkCPU() - cpuStart
				commits += admissionVersion(s) - version
				if err != nil || n != 127 {
					b.Fatalf("drain=%d error=%v", n, err)
				}
				counts, err := s.Counts()
				if err != nil || counts["pending_and_active"] != 128 || counts["deferred_discoveries"] != 1 {
					b.Fatalf("state=%v error=%v", counts, err)
				}
				if err := s.Close(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(elapsed.Microseconds())/1000/float64(b.N), "drain_ms/batch")
			b.ReportMetric(float64(commits)/float64(b.N), "commits/batch")
			b.ReportMetric(float64(cpu)/float64(b.N), "cpu_ns/batch")
		})
	}
}
