package frontier

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/iakinsey/delver/repetition"
)

func repeatedProcessWrites() (int64, int64) {
	raw, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return 0, 0
	}
	values := map[string]int64{}
	for _, line := range strings.Split(string(raw), "\n") {
		parts := strings.Fields(line)
		if len(parts) == 2 {
			values[parts[0]], _ = strconv.ParseInt(parts[1], 10, 64)
		}
	}
	return values["syscw:"], values["write_bytes:"]
}

// Isolate the historical commit phase. Use TMPDIR on persistent storage when
// measuring durability costs; preparation and database initialization are untimed.
func BenchmarkRepeatedHistoricalCommit(b *testing.B) {
	for _, size := range []int{1, 64} {
		b.Run(fmt.Sprintf("batch-%d", size), func(b *testing.B) {
			b.ReportAllocs()
			b.StopTimer()
			ctx := context.Background()
			var calls, bytes int64
			for n := 0; n < b.N; n++ {
				settings := repetition.Default()
				s, err := OpenStore(StoreParams{Path: b.TempDir(), RepeatedPages: &settings})
				if err != nil {
					b.Fatal(err)
				}
				batch := make([]RepeatedAnalysis, 1024)
				for i := range batch {
					c, links := repeatedFixture(fmt.Sprintf("mirror-%d.test", i%3), repeatedBody("commit benchmark"), i+1)
					c.URI += fmt.Sprintf("page/%d", i)
					c.EffectiveURI = c.URI
					batch[i], err = s.PrepareRepeatedAnalysis(ctx, string(c.RequestID), c, links)
					if err != nil {
						b.Fatal(err)
					}
				}
				beforeCalls, beforeBytes := repeatedProcessWrites()
				b.StartTimer()
				for start := 0; start < len(batch); start += size {
					if err = s.AnalyzeRepeatedBatch(ctx, batch[start:min(start+size, len(batch))], 1); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
				afterCalls, afterBytes := repeatedProcessWrites()
				calls += afterCalls - beforeCalls
				bytes += afterBytes - beforeBytes
				if err = s.Close(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(calls)/float64(b.N), "writes/op")
			b.ReportMetric(float64(bytes)/float64(b.N), "written-bytes/op")
			b.ReportMetric(float64(b.N*1024)/b.Elapsed().Seconds(), "records/s")
		})
	}
}
