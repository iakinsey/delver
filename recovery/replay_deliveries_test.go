package recovery

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestReplayDeliveryRecoveryRefetchesMissingObjectsAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	fp := frontier.StoreParams{Path: filepath.Join(root, "clone-frontier"), Retention: frontier.DefaultRetention()}
	s, err := frontier.OpenStore(fp)
	require.NoError(t, err)
	s.SetProtection(policy)
	qp := queue.CrawlQueueParams{Path: filepath.Join(root, "clone-requests"), CrawlID: "run", MaxAttempts: 3, AcceptFrontierGenerations: true}
	q, err := queue.NewCrawlQueue(qp)
	require.NoError(t, err)
	native := q.(interface {
		Close() error
		SaveOutputs(types.Message, []types.Message) error
		EndTransaction(types.Message, bool) error
	})
	var requests []message.FetcherRequest
	for i, uri := range []string{"http://one.example/", "http://two.example/"} {
		require.NoError(t, s.Admit(ctx, message.FetcherRequest{URI: uri}))
		rows, _, e := s.Pending(ctx, "", 10)
		require.NoError(t, e)
		var selected frontier.Candidate
		for _, c := range rows {
			if c.Request.URI == uri {
				selected = c
			}
		}
		selected, e = s.Reserve(ctx, selected)
		require.NoError(t, e)
		require.NoError(t, s.Published(selected))
		requests = append(requests, selected.Request)
		b, e := json.Marshal(selected.Request)
		require.NoError(t, e)
		msg := types.Message{ID: string(selected.Request.RequestID), Message: b, MessageType: types.FetcherRequestType}
		require.NoError(t, q.Put(msg, 0))
		if i == 0 {
			require.NoError(t, native.EndTransaction(msg, true))
		} else {
			require.NoError(t, native.SaveOutputs(msg, []types.Message{{ID: "uncopied", Message: json.RawMessage(`{"store_key":"uncopied-object"}`)}}))
		}
	}
	require.NoError(t, native.Close())
	require.NoError(t, s.Close())
	actualFrontier, actualQueue := fp.Path, qp.Path
	fp.Path, qp.Path = filepath.Join(root, "source-frontier"), filepath.Join(root, "source-requests")
	count, err := RecoverIsolatedDeliveries(ctx, actualFrontier, actualQueue, fp, qp, policy, requests)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	first, err := readReplayDeliveries(actualQueue, qp.CrawlID, requests)
	require.NoError(t, err)
	count, err = RecoverIsolatedDeliveries(ctx, actualFrontier, actualQueue, fp, qp, policy, requests)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	second, err := readReplayDeliveries(actualQueue, qp.CrawlID, requests)
	require.NoError(t, err)
	require.Equal(t, first, second)
	for _, r := range requests {
		var queued message.FetcherRequest
		require.NoError(t, json.Unmarshal(first[r.URI].Message.Message, &queued))
		require.NotEqual(t, r.RequestID, queued.RequestID)
		require.Equal(t, r.FrontierGeneration, queued.FrontierGeneration)
	}
}
