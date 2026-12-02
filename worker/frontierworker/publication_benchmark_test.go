package frontierworker

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types/message"
)

// Measures the complete durable publication protocol; fixture creation and
// completion are excluded. TMPDIR selects tmpfs or persistent-disk storage.
func BenchmarkDurablePublication(b *testing.B) {
	ctx := context.Background()
	root := b.TempDir()
	policy, e := protection.Open(filepath.Join(root, "protection.sqlite"))
	if e != nil {
		b.Fatal(e)
	}
	defer policy.Close()
	s, e := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(root, "frontier")})
	if e != nil {
		b.Fatal(e)
	}
	defer s.Close()
	s.SetProtection(policy)
	q, e := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(root, "queue"), CrawlID: "bench", MaxAttempts: 3})
	if e != nil {
		b.Fatal(e)
	}
	defer q.(interface{ Close() error }).Close()
	q.(interface{ SetProtection(*protection.Policy) }).SetProtection(policy)
	w, e := New(Params{Store: s, Output: q, Strategy: "breadth_first", LowWater: 128, BatchSize: 128, Window: 128}, "publisher")
	if e != nil {
		b.Fatal(e)
	}
	b.ResetTimer()
	b.StopTimer()
	for i := 0; i < b.N; i++ {
		requests := make([]message.FetcherRequest, 128)
		for j := range requests {
			requests[j] = message.FetcherRequest{URI: fmt.Sprintf("http://h-%d-%03d.test/page", i, j)}
		}
		if e := s.StageDiscovery(ctx, fmt.Sprint(i), requests); e != nil {
			b.Fatal(e)
		}
		if n, e := s.DrainDiscovery(ctx, 128); e != nil || n != 128 {
			b.Fatalf("fixture admission: %d %v", n, e)
		}
		b.StartTimer()
		e = w.publish(ctx)
		b.StopTimer()
		if e != nil {
			b.Fatal(e)
		}
		if n := q.Len(); n != 128 {
			b.Fatalf("published %d", n)
		}
		// Bounded native cleanup resets synthetic storage outside the timer.
		// It avoids interleaving one-record completion syncs with publication.
		all := func(string) bool { return true }
		if e := q.(interface {
			PurgeMatching(context.Context, func(string) bool) error
		}).PurgeMatching(ctx, all); e != nil {
			b.Fatal(e)
		}
		if e := s.PurgeMatching(ctx, all); e != nil {
			b.Fatal(e)
		}

	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*128), "ns/published-URL")
}
