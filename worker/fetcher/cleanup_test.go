package fetcher

import (
	"context"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/resource/objectstore"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanupDeletesOnlyAffectedTrackedResponseObjects(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<title>Harmless fixture</title>")
	}))
	defer proxy.Close()
	policy, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, e)
	defer policy.Close()
	store := objectstore.NewFilesystemObjectStore(objectstore.FilesystemObjectStoreParams{Path: t.TempDir()})
	c := config.Config{HTTPClient: config.HTTPClientConfig{Protection: policy, HTTPProxyUrl: proxy.URL, Timeout: time.Second, MaxResponseBytes: 1 << 20}}
	fetch := NewHttpFetcherWithConfig(HttpFetcherParams{ObjectStore: store}, c).(*httpFetcher)
	defer fetch.OnComplete()
	var inputs []types.Message
	var responses []message.FetcherResponse
	for _, host := range []string{"blocked.test", "allowed.test"} {
		m, e := types.NewMessage(message.FetcherRequest{URI: "http://" + host + "/", RequestID: types.NewV4()}, types.FetcherRequestType)
		require.NoError(t, e)
		out, e := fetch.OnMessageContext(context.Background(), m)
		require.NoError(t, e)
		response := out.(message.FetcherResponse)
		require.True(t, response.Success)
		require.NotEmpty(t, response.StoreKey)
		inputs = append(inputs, m)
		responses = append(responses, response)
	}
	_, e = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	require.NoError(t, fetch.PurgeMatching(context.Background(), match))
	require.NoError(t, fetch.VerifyNoMatches(context.Background(), match))
	_, e = store.Get(responses[0].StoreKey)
	require.True(t, os.IsNotExist(e))
	allowed, e := store.Get(responses[1].StoreKey)
	require.NoError(t, e)
	allowed.Close()
	// A durable handoff keeps the unrelated object for extraction.
	output, e := types.NewMessage(responses[1], types.FetcherResponseType)
	require.NoError(t, e)
	fetch.DiscardDelivery(inputs[1], []types.Message{output})
	allowed, e = store.Get(responses[1].StoreKey)
	require.NoError(t, e)
	allowed.Close()
	// A failed handoff without an output receipt must not leave an orphan body.
	m, e := types.NewMessage(message.FetcherRequest{URI: "http://allowed.test/failed-handoff", RequestID: types.NewV4()}, types.FetcherRequestType)
	require.NoError(t, e)
	out, e := fetch.OnMessage(m)
	require.NoError(t, e)
	orphan := out.(message.FetcherResponse)
	fetch.DiscardDelivery(m, nil)
	_, e = store.Get(orphan.StoreKey)
	require.True(t, os.IsNotExist(e))
}
