package frontierworker

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

type countingOriginQueue struct {
	queue.Queue
	attempts int
}

func (q *countingOriginQueue) PublicationReady(r message.FetcherRequest) (bool, error) {
	return q.Queue.(publicationAdmission).PublicationReady(r)
}
func (q *countingOriginQueue) TryPublication(r message.FetcherRequest) (func(), bool, error) {
	q.attempts++
	return q.Queue.(publicationAdmission).TryPublication(r)
}
func (q *countingOriginQueue) PutBatchContext(ctx context.Context, rows []types.Message, p int) ([]queue.EnqueueResult, error) {
	return q.Queue.(publicationBatchQueue).PutBatchContext(ctx, rows, p)
}

func TestPublicationDefersBusyWindowWithoutRepeatedSelection(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		for _, custom := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/custom=%t", strategy, custom), func(t *testing.T) {
				ctx := context.Background()
				p := flow.Default()
				p.Mode = "fixed"
				p.Concurrency = 8
				p.Maximum = 8
				c, err := flow.New(flow.WithBroker(ctx, flow.NewBroker(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 2})), t.Name(), p, nil)
				require.NoError(t, err)
				defer c.Close()
				s, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), MaxPending: 2048, Retry: &frontier.RetryPolicy{Share: .2, Base: flow.Duration(time.Second), Maximum: flow.Duration(time.Second), FailureThreshold: 3, HostCooldown: flow.Duration(time.Second), HostCooldownMax: flow.Duration(time.Second), ProbeInterval: flow.Duration(time.Second)}})
				require.NoError(t, err)
				defer s.Close()
				requests := make([]message.FetcherRequest, 1025)
				for i := 0; i < 1024; i++ {
					scheme := "http"
					if i%2 == 1 {
						scheme = "https"
					}
					requests[i].URI = fmt.Sprintf("%s://busy.test/%04d", scheme, i)
				}
				requests[1024].URI = "http://ready.test/page"
				require.NoError(t, s.StageDiscovery(ctx, "window", requests))
				for {
					n, e := s.DrainDiscovery(ctx, 128)
					require.NoError(t, e)
					if n == 0 {
						break
					}
				}
				q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "requests"), CrawlID: "filter", MaxAttempts: 3})
				require.NoError(t, err)
				defer q.(interface{ Close() error }).Close()
				q.(interface {
					SetOriginAdmission(*flow.Controller, int, int, int)
				}).SetOriginAdmission(c, 2, 2048, 2048)
				output := &countingOriginQueue{Queue: q}
				params := Params{Store: s, Output: output, Strategy: strategy, LowWater: 128, BatchSize: 128, Window: 2048}
				w, err := New(params, "publisher")
				require.NoError(t, err)
				if custom {
					w.Selector = frontier.Strategy(strategy)
				}
				for pass := 0; pass < 8; pass++ {
					require.NoError(t, w.publishReady(ctx))
				}
				require.EqualValues(t, 5, q.Len(), "both protocol origins and the unrelated host remain eligible")
				require.EqualValues(t, 5, w.step)
				require.LessOrEqual(t, output.attempts, 8, "busy windows should be filtered once, not selected once per deferred URL")
				counts, err := s.Counts()
				require.NoError(t, err)
				require.EqualValues(t, 1025, counts["pending_and_active"])
				require.Zero(t, counts["reserved"])
				require.EqualValues(t, 5, counts["dispatched"])
			})
		}
	}
}
