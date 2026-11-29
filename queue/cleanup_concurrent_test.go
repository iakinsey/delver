package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestBlockedFileDeliveryCannotResurrectAfterPurge(t *testing.T) {
	ctx := context.Background()
	p, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	root := t.TempDir()
	q := NewFileQueue(FileQueueParams{Path: filepath.Join(root, "queue"), DlqPath: filepath.Join(root, "failed"), Name: "fixture", MaxAttempts: 3}).(*fileQueue)
	require.NoError(t, q.Prepare())
	q.SetProtection(p)
	m, e := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://blocked.test/"}, StoreKey: types.UUID("synthetic-object")}, types.FetcherResponseType)
	require.NoError(t, e)
	require.NoError(t, q.Put(m, 0))
	leased, e := q.next()
	require.NoError(t, e)
	require.NotNil(t, leased)
	_, e = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	var objects []string
	ctx = protection.WithCleanupObjects(ctx, func(keys []string) error { objects = append(objects, keys...); return nil })
	require.NoError(t, q.PurgeMatching(ctx, match))
	require.Contains(t, objects, "synthetic-object")
	leased.LastError = "late failure"
	require.NoError(t, q.EndTransaction(*leased, false))
	require.NoError(t, q.VerifyNoMatches(ctx, match))
	require.Zero(t, q.Len())
	entries, e := os.ReadDir(q.dlqPath)
	require.NoError(t, e)
	require.Empty(t, entries)
	raw, _ := json.Marshal(leased)
	require.NoError(t, verifyPayload([]byte(`{"uri":"http://good.test/"}`), match))
	require.NotEmpty(t, raw)
}

func TestBlockedCrawlAcknowledgementsReleaseDurableCapacity(t *testing.T) {
	for _, count := range []int{18, 180} {
		for _, success := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d/%t", count, success), func(t *testing.T) {
				q, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "blocked-ack", MaxAttempts: 3})
				require.NoError(t, err)
				defer q.(io.Closer).Close()
				p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
				require.NoError(t, err)
				defer p.Close()
				native := q.(*crawlQueue)
				native.SetProtection(p)
				for i := 0; i < count; i++ {
					require.NoError(t, q.Put(crawlRequest(t, fmt.Sprintf("http://blocked.test/%d", i)), 0))
				}
				q.Start()
				var leased []types.Message
				for i := 0; i < count; i++ {
					leased = append(leased, receiveCrawl(t, q))
				}
				response, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://blocked.test/0"}, StoreKey: "retained-cleanup-object"}, types.FetcherResponseType)
				require.NoError(t, err)
				require.NoError(t, native.SaveOutputs(leased[0], []types.Message{response}))
				_, err = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
				require.ErrorIs(t, err, protection.ErrBlocked)
				for _, m := range leased {
					require.NoError(t, q.EndTransaction(m, success))
				}
				require.Zero(t, q.Len(), "blocked acknowledgements must not leave leased records above the refill watermark")
				counts, err := native.Counts()
				require.NoError(t, err)
				require.Zero(t, counts["leased"])
				_, found, err := native.LoadOutputs(leased[0])
				require.NoError(t, err)
				require.True(t, found, "retain references until physical object cleanup")
				var removed []string
				ctx := protection.WithCleanupObjects(context.Background(), func(keys []string) error { removed = append(removed, keys...); return nil })
				match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
				require.NoError(t, native.PurgeMatching(ctx, match))
				require.Contains(t, removed, "retained-cleanup-object")
				require.NoError(t, native.VerifyNoMatches(context.Background(), match))
				// A late acknowledgement after deletion must not recreate the record.
				require.NoError(t, q.EndTransaction(leased[0], success))
				require.NoError(t, native.VerifyNoMatches(context.Background(), match))
				require.NoError(t, q.Put(crawlRequest(t, "http://allowed.test/"), 0))
				allowed := receiveCrawl(t, q)
				require.NoError(t, q.EndTransaction(allowed, true))
				require.Zero(t, q.Len())
			})
		}
	}
}
