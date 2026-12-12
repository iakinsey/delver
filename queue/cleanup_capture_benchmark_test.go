package queue

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
)

// Run only on a closed disposable copy in the isolated experiment service.
// This measures queue cleanup, not application HTML throughput. The captured
// policy and parameters are required; no destinations or workers are started.
func BenchmarkCapturedQueueCleanupPass(b *testing.B) {
	path, err := filepath.EvalSymlinks(os.Getenv("DELVER_QUEUE_CAPTURE"))
	if err != nil || !strings.HasPrefix(path, "/var/lib/delver-experiments/") {
		b.Fatal("DELVER_QUEUE_CAPTURE must name a closed disposable experiment queue", err)
	}
	var params CrawlQueueParams
	var policy protection.RecoveryPolicy
	for _, v := range []struct {
		env   string
		value interface{}
	}{
		{"DELVER_QUEUE_PARAMETERS", &params}, {"DELVER_QUEUE_POLICY", &policy},
	} {
		raw, err := os.ReadFile(os.Getenv(v.env))
		if err != nil {
			b.Fatal(v.env, err)
		}
		if err = json.Unmarshal(raw, v.value); err != nil {
			b.Fatal(v.env, err)
		}
	}
	if err = policy.Validate(); err != nil {
		b.Fatal(err)
	}
	params.Path = path
	limit := int64(32768)
	if value := os.Getenv("DELVER_QUEUE_CLEANUP_RECORDS"); value != "" {
		limit, err = strconv.ParseInt(value, 10, 64)
		if err != nil || limit < 128 {
			b.Fatal("invalid cleanup record limit")
		}
	}
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	b.ReportAllocs()
	b.ResetTimer()
	total := int64(0)
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		raw, err := NewCrawlQueue(params)
		if err != nil {
			b.Fatal(err)
		}
		q := raw.(*crawlQueue)
		ctx, cancel := context.WithCancel(context.Background())
		scanned := int64(0)
		ctx = protection.WithCleanupReporter(ctx, func(n int64) {
			scanned += n
			if scanned >= limit {
				cancel()
			}
		})
		b.StartTimer()
		err = q.PurgeMatching(ctx, matcher.Matches)
		b.StopTimer()
		cancel()
		closeErr := q.Close()
		if !errors.Is(err, context.Canceled) || scanned < limit {
			b.Fatalf("bounded cleanup did not traverse requested records: %d %v", scanned, err)
		}
		if closeErr != nil {
			b.Fatal(closeErr)
		}
		total += scanned
		b.StartTimer()
	}
	b.StopTimer()
	b.ReportMetric(float64(total)/float64(b.N), "records/op")
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(total), "ns/record")
}
