package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func restoredOutput(t *testing.T, input types.Message) types.Message {
	t.Helper()
	var r message.FetcherRequest
	require.NoError(t, json.Unmarshal(input.Message, &r))
	out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: r, HTTPCode: 503}, types.FetcherResponseType)
	require.NoError(t, err)
	out.ID = "durable-response"
	return out
}

func TestNativeDeliveryRestoreKeepsOutputsAttemptsIdentityAndRecovery(t *testing.T) {
	for _, saved := range []bool{false, true} {
		for _, failed := range []bool{false, true} {
			t.Run(fmt.Sprintf("saved=%t/failed=%t", saved, failed), func(t *testing.T) {
				ctx := context.Background()
				params := CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "run", MaxAttempts: 3, AcceptFrontierGenerations: true}
				base, err := NewCrawlQueue(params)
				require.NoError(t, err)
				q := base.(*crawlQueue)
				old := crawlRequest(t, "http://restore.test/")
				require.NoError(t, q.Put(old, 0))
				require.NoError(t, q.EndTransaction(old, true))
				input := crawlRequest(t, "http://restore.test/")
				input.ID = "native-input"
				input.Attempts = 2
				var outputs []types.Message
				if saved {
					outputs = []types.Message{restoredOutput(t, input)}
				}
				require.NoError(t, q.RestoreNativeDelivery(ctx, input, outputs, saved, failed))
				read := func() crawlRecord {
					var got crawlRecord
					key, err := q.key(input)
					require.NoError(t, err)
					require.NoError(t, q.db.View(func(tx *badger.Txn) error {
						item, err := tx.Get(key)
						if err != nil {
							return err
						}
						return item.Value(func(raw []byte) error { return json.Unmarshal(raw, &got) })
					}))
					return got
				}
				first := read()
				require.NoError(t, q.RestoreNativeDelivery(ctx, input, outputs, saved, failed))
				require.Equal(t, first, read(), "replay reset queue age or delivery ownership")
				require.NoError(t, q.Close())
				base, err = NewCrawlQueue(params)
				require.NoError(t, err)
				q = base.(*crawlQueue)
				defer q.Close()
				if failed {
					rows, err := q.Failed(0, 10)
					require.NoError(t, err)
					require.Len(t, rows, 1)
					require.Equal(t, input.ID, rows[0].MessageID)
					require.Equal(t, 2, rows[0].Attempts)
					require.NoError(t, q.Recover(rows[0].ID, false))
				}
				require.NoError(t, q.Start())
				got := receiveCrawl(t, q)
				require.Equal(t, input.ID, got.ID)
				if !failed {
					require.Equal(t, 2, got.Attempts)
				}
				var want, actual message.FetcherRequest
				require.NoError(t, json.Unmarshal(input.Message, &want))
				require.NoError(t, json.Unmarshal(got.Message, &actual))
				require.Equal(t, want.RequestID, actual.RequestID)
				loaded, found, err := q.LoadOutputs(got)
				require.NoError(t, err)
				require.Equal(t, saved, found)
				if saved {
					require.True(t, reflect.DeepEqual(outputs, loaded), "saved responses changed")
				}
				require.NoError(t, q.EndTransaction(got, true))
				require.Zero(t, q.Len())
			})
		}
	}
}

func TestNativeQueueRestoreNeverDiscardsUnsettledLegacyOutputs(t *testing.T) {
	ctx := context.Background()
	base, err := NewCrawlQueue(CrawlQueueParams{Path: t.TempDir(), CrawlID: "run", MaxAttempts: 3})
	require.NoError(t, err)
	q := base.(*crawlQueue)
	defer q.Close()
	old := crawlRequest(t, "http://restore.test/")
	require.NoError(t, q.Put(old, 0))
	outputs := []types.Message{restoredOutput(t, old)}
	require.NoError(t, q.SaveOutputs(old, outputs))
	require.ErrorContains(t, q.SuppressNativeRestored(ctx, []string{"http://restore.test/"}), "settle legacy delivery outputs")
	incoming := crawlRequest(t, "http://restore.test/")
	incoming.ID = "replacement"
	require.ErrorContains(t, q.RestoreNativeDelivery(ctx, incoming, nil, false, false), "settle legacy delivery outputs")
	loaded, found, err := q.LoadOutputs(old)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, outputs, loaded)
	require.EqualValues(t, 1, q.Len())
	// The ordinary successful acknowledgment settles the old outbox. Native
	// restoration never manufactures this acknowledgment on the caller's behalf.
	require.NoError(t, q.EndTransaction(old, true))
	require.NoError(t, q.SuppressNativeRestored(ctx, []string{"http://restore.test/"}))
	require.NoError(t, q.RestoreNativeDelivery(ctx, incoming, nil, false, false))
	require.EqualValues(t, 1, q.Len())
}

func TestNativeQueueRestoreProtectionCancellationAndInputValidation(t *testing.T) {
	ctx := context.Background()
	base, err := NewCrawlQueue(CrawlQueueParams{Path: t.TempDir(), CrawlID: "run", MaxAttempts: 3})
	require.NoError(t, err)
	q := base.(*crawlQueue)
	defer q.Close()
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	q.SetProtection(policy)
	input := crawlRequest(t, "http://blocked.test/")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, q.RestoreNativeDelivery(canceled, input, nil, false, false), context.Canceled)
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.ErrorIs(t, q.RestoreNativeDelivery(ctx, input, nil, false, false), protection.ErrBlocked)
	require.ErrorIs(t, q.SuppressNativeRestored(ctx, []string{"http://blocked.test/"}), protection.ErrBlocked)
	require.Zero(t, q.Len())
	input = crawlRequest(t, "http://allowed.test/")
	require.Error(t, q.RestoreNativeDelivery(ctx, input, []types.Message{{MessageType: types.CompositeAnalysisType}}, true, false))
	require.Error(t, q.RestoreNativeDelivery(ctx, input, nil, false, true))
	require.Zero(t, q.Len())
}
