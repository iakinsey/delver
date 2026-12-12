package frontierworker

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
	"time"
)

func TestNativePublicationFindsReadySiblingBehindBusyOrigin(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
			t.Run(fmt.Sprintf("%s/repeated=%v", strategy, repeated), func(t *testing.T) {
				ctx := context.Background()
				p := flow.Default()
				p.Mode = "fixed"
				p.Concurrency = 8
				p.Maximum = 8
				p.RefillBatch = 16
				p.CandidateWindow = 16
				p.QueueHardLimit = 32
				c, err := flow.New(flow.WithBroker(ctx, flow.NewBroker(flow.ExecutionLimits{Concurrency: 8, HostConcurrency: 1})), t.Name(), p, nil)
				require.NoError(t, err)
				defer c.Close()
				params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), OriginDelay: frontier.Lifetime(time.Nanosecond)}
				if repeated {
					r := repetition.Default()
					params.RepeatedPages = &r
				}
				s, err := frontier.OpenStore(params)
				require.NoError(t, err)
				defer s.Close()
				for _, uri := range []string{"http://busy.example.test/pending", "http://ready.example.test/pending"} {
					require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
				}
				for {
					state, err := s.PrepareOriginCatalog(ctx, 128)
					require.NoError(t, err)
					if state.Phase == "ready" {
						break
					}
				}
				for {
					state, err := s.VerifyOriginCatalog(ctx, 128)
					require.NoError(t, err)
					if state.Verified {
						break
					}
				}
				require.NoError(t, s.ActivateOriginCatalog(ctx, func() error { return nil }))
				for {
					state, err := s.CompactOriginCatalog(ctx, 128)
					require.NoError(t, err)
					if state.Compacted {
						break
					}
				}
				q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "siblings", MaxAttempts: 3})
				require.NoError(t, err)
				defer q.(interface{ Close() error }).Close()
				q.(interface {
					SetOriginAdmission(*flow.Controller, int, int, int)
				}).SetOriginAdmission(c, 1, 16, 32)
				body, err := json.Marshal(message.FetcherRequest{URI: "http://busy.example.test/already", RequestID: types.NewV4()})
				require.NoError(t, err)
				require.NoError(t, q.Put(types.Message{MessageType: types.FetcherRequestType, Message: body}, 0))
				w, err := New(Params{Store: s, Output: q, Strategy: strategy}, "publisher")
				require.NoError(t, err)
				w.SetFlow(c, p)
				w.SetPublisherAdmission(true)
				require.NoError(t, w.publishReady(ctx))
				require.EqualValues(t, 2, q.Len(), "busy canonical-site head hid its ready sibling origin")
				require.EqualValues(t, 1, w.step)
				counts, err := s.Counts()
				require.NoError(t, err)
				require.Zero(t, counts["reserved"])
				require.EqualValues(t, 1, counts["dispatched"])
			})
		}
	}
}
