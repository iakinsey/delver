package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

// Isolate the cost of a pending-index wrap with one live delivery. Synthetic
// deleted keys reproduce retained index history; no destination is contacted.
func BenchmarkQueuePendingRetainedHistory(b *testing.B) {
	for _, history := range []int{0, 1_000_000} {
		b.Run(fmt.Sprint(history), func(b *testing.B) {
			base, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(b.TempDir(), "requests"), CrawlID: "queue-history", MaxAttempts: 3})
			require.NoError(b, err)
			q := base.(*crawlQueue)
			defer q.Close()
			pin := q.db.NewTransaction(false)
			defer pin.Discard()
			for start := 0; start < history; start += 128 {
				end := min(start+128, history)
				require.NoError(b, q.db.Update(func(tx *badger.Txn) error {
					for n := start; n < end; n++ {
						key := []byte(fmt.Sprintf("pending\x00queue-history\x00http://a-retired.test/%012d", n))
						if err := tx.Set(key, []byte{1}); err != nil {
							return err
						}
					}
					return nil
				}))
				require.NoError(b, q.db.Update(func(tx *badger.Txn) error {
					for n := start; n < end; n++ {
						key := []byte(fmt.Sprintf("pending\x00queue-history\x00http://a-retired.test/%012d", n))
						if err := tx.Delete(key); err != nil {
							return err
						}
					}
					return nil
				}))
			}
			require.NoError(b, q.db.Flatten(1))
			ctx := context.Background()
			p := flow.Default()
			p.Concurrency = 2
			p.Maximum = 2
			controller, err := flow.New(flow.WithBroker(ctx, flow.NewBroker(flow.ExecutionLimits{Concurrency: 2, HostConcurrency: 2})), b.Name(), p, nil)
			require.NoError(b, err)
			defer controller.Close()
			q.SetOriginAdmission(controller, 2, 64, 32)
			raw, err := json.Marshal(message.FetcherRequest{URI: "http://z-ready.test/", RequestID: types.NewV4()})
			require.NoError(b, err)
			require.NoError(b, q.Put(types.Message{ID: "ready", MessageType: types.FetcherRequestType, Message: raw}, 0))
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				q.originCursor = nil
				_, delivery, release, err := q.originCandidate(ctx)
				require.NoError(b, err)
				require.NotNil(b, delivery)
				require.NotNil(b, release)
				release()
			}
			b.StopTimer()
			b.ReportMetric(float64(history), "retained_deleted_keys")
		})
	}
}
