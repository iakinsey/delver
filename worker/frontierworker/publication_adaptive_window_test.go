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
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

type scoredNativeStore struct {
	*frontier.Store
	scores     map[string]float64
	scoreDelay time.Duration
}

func (s *scoredNativeStore) Scores([]frontier.Candidate) (map[string]float64, error) {
	time.Sleep(s.scoreDelay)
	return s.scores, nil
}

type timedAdaptiveSelector struct{}

func (timedAdaptiveSelector) Select(candidates []frontier.Candidate, last string, step uint64, scores map[string]float64) int {
	time.Sleep(20 * time.Millisecond)
	return frontier.Strategy("adaptive").Select(candidates, last, step, scores)
}

func TestNativeAdaptiveUsesConfiguredCandidateWindowForScores(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprint(custom), func(t *testing.T) {
			ctx := context.Background()
			p := flow.Default()
			p.Concurrency = 8
			p.Maximum = 8
			p.RefillBatch = 1
			p.CandidateWindow = 64
			p.QueueHardLimit = 128
			controller, err := flow.New(flow.WithBroker(ctx, flow.NewBroker(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 2})), t.Name(), p, nil)
			require.NoError(t, err)
			defer controller.Close()
			store, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier")})
			require.NoError(t, err)
			defer store.Close()
			scores := map[string]float64{}
			for n := 0; n < 32; n++ {
				host := fmt.Sprintf("scored-%02d.test", n)
				require.NoError(t, store.Admit(ctx, message.FetcherRequest{URI: "http://" + host + "/"}))
				scores[host] = float64(n)
			}
			for {
				state, e := store.PrepareOriginCatalog(ctx, 128)
				require.NoError(t, e)
				if state.Phase == "ready" {
					break
				}
			}
			for {
				state, e := store.VerifyOriginCatalog(ctx, 128)
				require.NoError(t, e)
				if state.Verified {
					break
				}
			}
			require.NoError(t, store.ActivateOriginCatalog(ctx, func() error { return nil }))
			for {
				state, e := store.CompactOriginCatalog(ctx, 128)
				require.NoError(t, e)
				if state.Compacted {
					break
				}
			}
			output, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "requests"), CrawlID: "adaptive-window", MaxAttempts: 3})
			require.NoError(t, err)
			defer output.(interface{ Close() error }).Close()
			output.(interface {
				SetOriginAdmission(*flow.Controller, int, int, int)
			}).SetOriginAdmission(controller, 2, 64, 128)
			w, err := New(Params{Store: &scoredNativeStore{Store: store, scores: scores, scoreDelay: 20 * time.Millisecond}, Output: output, Strategy: "adaptive"}, "publisher")
			require.NoError(t, err)
			w.SetFlow(controller, p)
			w.SetPublisherAdmission(true)
			if custom {
				w.Selector = timedAdaptiveSelector{}
			}
			require.NoError(t, w.publishReady(ctx))
			require.EqualValues(t, 1, output.Len())
			minimum := 20.0
			if custom {
				minimum = 40
			}
			require.GreaterOrEqual(t, controller.Snapshot().Latencies["publisher_selection"].Maximum, minimum, "score reads and custom policy must be included in selection time")
			pending, _, err := store.Pending(ctx, "", 64)
			require.NoError(t, err)
			require.Len(t, pending, 31)
			for _, c := range pending {
				require.NotEqual(t, "http://scored-31.test/", c.Request.URI, "highest-scoring candidate was hidden by the refill size")
			}
		})
	}
}
