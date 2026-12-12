package frontierworker

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

type projectionOwnerStore struct {
	*frontier.Store
	flushes int
}

func (s *projectionOwnerStore) FlushRepeated(ctx context.Context, writer repetition.Writer) error {
	s.flushes++
	return s.Store.FlushRepeated(ctx, writer)
}

type projectionOwnerReport struct {
	revision int64
	urls     int
}

func (r *projectionOwnerReport) Discover(_ context.Context, urls []report.URL) error {
	r.urls += len(urls)
	return nil
}
func (*projectionOwnerReport) Response(context.Context, string, int) error { return nil }
func (r *projectionOwnerReport) RepeatedPages(updates []repetition.Update) error {
	for _, u := range updates {
		r.revision = max(r.revision, u.Revision)
	}
	return nil
}

func TestPublisherOwnsDurableProjectionForConnectedAccumulator(t *testing.T) {
	for _, connected := range []bool{false, true} {
		t.Run(map[bool]string{false: "standalone", true: "connected"}[connected], func(t *testing.T) {
			ctx := context.Background()
			settings := repetition.Default()
			params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "frontier"), RepeatedPages: &settings}
			s, err := frontier.OpenStore(params)
			require.NoError(t, err)
			require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: "https://source.test/"}))
			candidates, err := s.Candidates(ctx, "breadth_first", "", 1)
			require.NoError(t, err)
			require.Len(t, candidates, 1)
			source, err := s.Reserve(ctx, candidates[0])
			require.NoError(t, err)
			require.NoError(t, s.Published(source))
			before, err := s.RepeatedPages(ctx, "", "", 1)
			require.NoError(t, err)
			wrapped := &projectionOwnerStore{Store: s}
			r := &projectionOwnerReport{}
			a, err := New(Params{Store: wrapped, Scope: "open_web"}, "accumulator")
			require.NoError(t, err)
			a.SetPublisherAdmission(connected)
			a.SetReporter(r)
			c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: source.Request, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.UrlField: []string{"https://first.test/", "https://second.test/"}}}
			body, err := json.Marshal(c)
			require.NoError(t, err)
			_, err = a.OnMessageContext(ctx, types.Message{ID: "delivery", Message: body})
			require.NoError(t, err)
			require.Equal(t, 2, r.urls, "discovery edges must still be reported")
			if connected {
				require.Zero(t, wrapped.flushes)
				require.Zero(t, r.revision)
			} else {
				require.Equal(t, 1, wrapped.flushes)
				require.Positive(t, r.revision)
			}
			view, err := s.RepeatedPages(ctx, "", "", 1)
			require.NoError(t, err)
			require.Greater(t, view.Revision, before.Revision, "the delivered analysis must add durable projection work")
			require.NoError(t, s.Close())
			s, err = frontier.OpenStore(params)
			require.NoError(t, err)
			defer s.Close()
			q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "projection", MaxAttempts: 3})
			require.NoError(t, err)
			defer q.(interface{ Close() error }).Close()
			publisher, err := New(Params{Store: s, Output: q}, "publisher")
			require.NoError(t, err)
			publisher.SetReporter(r)
			_, err = publisher.OnMessageContext(ctx, types.Message{})
			require.NoError(t, err)
			require.GreaterOrEqual(t, r.revision, view.Revision, "unprojected durable updates must survive restart")
		})
	}
}
