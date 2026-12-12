package queue

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/flow"
	"github.com/stretchr/testify/require"
)

func TestRequestQueueTransactionPhasesReachController(t *testing.T) {
	c, err := flow.New(context.Background(), t.Name(), flow.Default(), nil)
	require.NoError(t, err)
	defer c.Close()
	q, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "timing", MaxAttempts: 3})
	require.NoError(t, err)
	native := q.(*crawlQueue)
	defer native.Close()
	native.SetOriginAdmission(c, 2, 16, 64)
	require.NoError(t, q.Put(crawlRequest(t, "http://example.test/a"), 0))
	snapshot := c.Snapshot()
	for _, name := range []string{"request_queue_write_wait", "request_queue_operation", "request_queue_transaction_overhead", "request_queue_accounting"} {
		require.Positive(t, snapshot.Counters["timing_"+name+"_count"], name)
		require.Positive(t, snapshot.Latencies[name].Count, name)
	}
}
