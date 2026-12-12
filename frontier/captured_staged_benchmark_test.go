package frontier

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/iakinsey/delver/types/message"
)

// The same raw-representation screen as frontierlab, without early known-URL
// coalescing or live classification. This is not the complete production path.
func BenchmarkCapturedStageRepresentation(b *testing.B) {
	f, err := os.Open(os.Getenv("DELVER_FRONTIERLAB_STAGED"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	type chunk struct {
		receipt  string
		requests []message.FetcherRequest
	}
	var chunks []chunk
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	for scan.Scan() {
		var row struct {
			Receipt string
			Request message.FetcherRequest
		}
		if err = json.Unmarshal(scan.Bytes(), &row); err != nil {
			b.Fatal(err)
		}
		if len(chunks) == 0 || chunks[len(chunks)-1].receipt != row.Receipt {
			chunks = append(chunks, chunk{receipt: row.Receipt})
		}
		i := len(chunks) - 1
		chunks[i].requests = append(chunks[i].requests, row.Request)
	}
	if err = scan.Err(); err != nil {
		b.Fatal(err)
	}
	if b.N > len(chunks) {
		b.Fatal("fixed iteration count must not exceed captured chunks")
	}
	s, err := OpenStore(StoreParams{Path: b.TempDir(), CacheBudgetMB: 64})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	latencies := make([]int64, b.N)
	total := 0
	cpuStarted := capturedFamilyCPU(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		if err = s.StageDiscovery(ctx, chunks[i].receipt, chunks[i].requests); err != nil {
			b.Fatal(err)
		}
		latencies[i] = time.Since(start).Nanoseconds()
		total += len(chunks[i].requests)
	}
	b.StopTimer()
	b.ReportMetric((capturedFamilyCPU(b)-cpuStarted)*1000/float64(b.N), "cpu_ms/chunk")
	counts, err := s.Counts()
	if err != nil {
		b.Fatal(err)
	}
	if counts["deferred_discoveries"] != int64(total) {
		b.Fatal("staging lost records", counts["deferred_discoveries"], total)
	}
	b.ReportMetric(float64(total)/float64(b.N), "events/chunk")
	if path := os.Getenv("DELVER_FRONTIERLAB_LATENCIES"); path != "" {
		raw, _ := json.Marshal(map[string]interface{}{"scope": "staged representation, no admission/coalescing", "engine": "current", "ns": latencies, "events": total, "chunks": b.N})
		if err = os.WriteFile(path, raw, 0600); err != nil {
			b.Fatal(err)
		}
	}
}
