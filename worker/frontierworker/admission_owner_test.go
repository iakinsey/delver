package frontierworker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestPublisherOwnedAdmissionPreservesDurableStaging(t *testing.T) {
	for _, connected := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "connected"}[connected], func(t *testing.T) {
			ctx := context.Background()
			params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier")}
			s, err := frontier.OpenStore(params)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()
			a, err := New(Params{Store: s, Scope: "open_web"}, "accumulator")
			require.NoError(t, err)
			a.SetPublisherAdmission(connected)
			c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://source.test/", RequestID: "source"}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.UrlField: []string{"https://first.test/", "https://second.test/"}}}
			body, err := json.Marshal(c)
			require.NoError(t, err)
			delivery := types.Message{ID: "delivery", Message: body}
			_, err = a.OnMessageContext(ctx, delivery)
			require.NoError(t, err)
			counts, err := s.Counts()
			require.NoError(t, err)
			if connected {
				require.EqualValues(t, 2, counts["deferred_discoveries"])
				require.Zero(t, counts["pending_and_active"])
			} else {
				require.Zero(t, counts["deferred_discoveries"])
				require.EqualValues(t, 2, counts["pending_and_active"])
			}
			// A crash after the analysis acknowledgment must leave every discovery durable.
			require.NoError(t, s.Close())
			s, err = frontier.OpenStore(params)
			require.NoError(t, err)
			q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "ownership", MaxAttempts: 3})
			require.NoError(t, err)
			defer q.(interface{ Close() error }).Close()
			publisher, err := New(Params{Store: s, Output: q, Strategy: "breadth_first"}, "publisher")
			require.NoError(t, err)
			_, err = publisher.OnMessageContext(ctx, types.Message{})
			require.NoError(t, err)
			require.EqualValues(t, 2, q.Len())
			a.Store = s
			_, err = a.OnMessageContext(ctx, delivery)
			require.NoError(t, err)
			counts, err = s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 2, counts["admitted"])
			require.Zero(t, counts["deferred_discoveries"])
		})
	}
}

func TestPublisherOwnedSeedAdmissionPreservesReplayAndRestart(t *testing.T) {
	for _, connected := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "connected"}[connected], func(t *testing.T) {
			ctx := context.Background()
			params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier")}
			s, err := frontier.OpenStore(params)
			require.NoError(t, err)
			a := &Admission{Store: s}
			a.SetPublisherAdmission(connected)
			body, err := json.Marshal(message.FetcherRequest{URI: "https://seed.test/"})
			require.NoError(t, err)
			delivery := types.Message{ID: "seed-delivery", Message: body}
			_, err = a.OnMessageContext(ctx, delivery)
			require.NoError(t, err)
			counts, err := s.Counts()
			require.NoError(t, err)
			if connected {
				require.EqualValues(t, 1, counts["deferred_discoveries"])
				require.Zero(t, counts["admitted"])
			} else {
				require.Zero(t, counts["deferred_discoveries"])
				require.EqualValues(t, 1, counts["admitted"])
			}
			require.NoError(t, s.Close())
			s, err = frontier.OpenStore(params)
			require.NoError(t, err)
			defer s.Close()
			a.Store = s
			_, err = a.OnMessageContext(ctx, delivery)
			require.NoError(t, err)
			_, err = s.DrainDiscovery(ctx, 128)
			require.NoError(t, err)
			counts, err = s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 1, counts["admitted"])
			require.Zero(t, counts["deferred_discoveries"])
		})
	}
}
