package recovery

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func replayFixture(t *testing.T) (string, protection.RecoveryPolicy) {
	t.Helper()
	root := t.TempDir()
	policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	require.NoError(t, e)
	_, e = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	p := policy.RecoveryPolicy()
	require.NoError(t, policy.Close())
	path := filepath.Join(root, "frontier")
	s, e := frontier.OpenStore(frontier.StoreParams{Path: path})
	require.NoError(t, e)
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://allowed.test/"}))
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://blocked.test/"}))
	require.NoError(t, s.StageDiscovery(context.Background(), "receipt", []message.FetcherRequest{{URI: "http://allowed.test/two", Origin: "http://blocked.test/"}, {URI: "http://blocked.test/three"}}))
	require.NoError(t, s.Close())
	return path, p
}

func TestFrontierReplayProtectionAndExactStoredRoundTrip(t *testing.T) {
	path, policy := replayFixture(t)
	var stream bytes.Buffer
	_, e := ExportFrontierReplay(context.Background(), path, &stream, policy)
	require.Error(t, e, "filtering individual rows would corrupt receipt accounting")
	s, e := frontier.OpenStore(frontier.StoreParams{Path: path})
	require.NoError(t, e)
	require.NoError(t, s.PurgeMatching(context.Background(), protection.NewMatcher(policy.Entries, policy.Targets).Matches))
	require.NoError(t, s.Close())
	stream.Reset()
	proof, e := ExportFrontierReplay(context.Background(), path, &stream, policy)
	require.NoError(t, e)
	require.Zero(t, proof.Omitted)
	require.Zero(t, proof.Modified)
	require.Equal(t, proof.SourceSHA256, proof.SHA256)
	target := filepath.Join(t.TempDir(), "restored")
	restored, e := RestoreFrontierReplay(context.Background(), target, bytes.NewReader(stream.Bytes()))
	require.NoError(t, e)
	require.Equal(t, proof, restored)
	var again bytes.Buffer
	second, e := ExportFrontierReplay(context.Background(), target, &again, policy)
	require.NoError(t, e)
	require.Equal(t, proof.SHA256, second.SHA256)
	require.Zero(t, second.Modified)
	require.Zero(t, second.Omitted)
	_, e = RestoreFrontierReplay(context.Background(), target, bytes.NewReader(stream.Bytes()))
	require.Error(t, e)
}

func TestFrontierReplayRejectsIncompleteCorruptAndCancelled(t *testing.T) {
	path, policy := replayFixture(t)
	s, e := frontier.OpenStore(frontier.StoreParams{Path: path})
	require.NoError(t, e)
	require.NoError(t, s.PurgeMatching(context.Background(), protection.NewMatcher(policy.Entries, policy.Targets).Matches))
	require.NoError(t, s.Close())
	var stream bytes.Buffer
	_, e = ExportFrontierReplay(context.Background(), path, &stream, policy)
	require.NoError(t, e)
	raw := stream.Bytes()
	for _, n := range []int{0, len(raw) / 2, len(raw) - 8} {
		target := filepath.Join(t.TempDir(), "incomplete")
		_, e = RestoreFrontierReplay(context.Background(), target, bytes.NewReader(raw[:n]))
		require.Error(t, e)
		_, e = os.Stat(target)
		require.True(t, os.IsNotExist(e))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, e = ExportFrontierReplay(ctx, path, &bytes.Buffer{}, policy)
	require.ErrorIs(t, e, context.Canceled)
}

func TestFrontierReplayRejectsBodyAndOwnerLock(t *testing.T) {
	path, policy := replayFixture(t)
	s, e := frontier.OpenStore(frontier.StoreParams{Path: path})
	require.NoError(t, e)
	require.NoError(t, s.PurgeMatching(context.Background(), protection.NewMatcher(policy.Entries, policy.Targets).Matches))
	require.NoError(t, s.Close())
	db, e := badger.Open(badger.DefaultOptions(path).WithLogger(nil))
	require.NoError(t, e)
	_, e = ExportFrontierReplay(context.Background(), path, &bytes.Buffer{}, policy)
	require.Error(t, e, "a live owner's lock must not be bypassed")
	require.NoError(t, db.Update(func(tx *badger.Txn) error {
		return tx.Set([]byte("meta/unexpected"), []byte(`{"features":{"text":"harmless synthetic body"}}`))
	}))
	require.NoError(t, db.Close())
	_, e = ExportFrontierReplay(context.Background(), path, &bytes.Buffer{}, policy)
	require.Error(t, e)
	require.Contains(t, e.Error(), "body output")
}

func TestReplayRequestQueuePreservesDeliveryIdentity(t *testing.T) {
	_, policy := replayFixture(t)
	path := filepath.Join(t.TempDir(), "requests")
	params := queue.CrawlQueueParams{Path: path, CrawlID: "fixture", MaxAttempts: 3}
	q, e := queue.NewCrawlQueue(params)
	require.NoError(t, e)
	m, e := types.NewMessage(message.FetcherRequest{URI: "http://allowed.test/", RequestID: "durable-id", FrontierGeneration: "generation"}, types.FetcherRequestType)
	require.NoError(t, e)
	require.NoError(t, q.Put(m, 0))
	require.NoError(t, q.Prepare())
	require.NoError(t, q.(interface{ Close() error }).Close())
	var stream bytes.Buffer
	proof, e := ExportReplayDatabase(context.Background(), path, "requests", &stream, policy)
	require.NoError(t, e)
	target := filepath.Join(t.TempDir(), "restored")
	actual, e := RestoreFrontierReplay(context.Background(), target, &stream)
	require.NoError(t, e)
	require.Equal(t, proof, actual)
	params.Path = target
	q, e = queue.NewCrawlQueue(params)
	require.NoError(t, e)
	defer q.(interface{ Close() error }).Close()
	require.NoError(t, q.Prepare())
	require.EqualValues(t, 1, q.Len())
}
