package application

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestRestartWithBlockedRequestsDoesNotStarveFrontier(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	var allowed, blocked atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Hostname() == "blocked.test" {
			blocked.Add(1)
		}
		n := allowed.Add(1)
		rw.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(rw, `<title>Fixture %d</title><a href="http://allowed.test/page/%d">next</a>`, n, n)
	}))
	defer proxy.Close()
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"http://allowed.test/"}
	d.Scope = "open_web"
	d.Proxy = ProxySettings{Mode: "http", URL: proxy.URL}
	d.RequestDelay = "0s"
	d.MaxDepth = 100000
	d.Fetch.Mode = "fixed"
	d.Fetch.Concurrency, d.Fetch.Minimum, d.Fetch.Maximum = 4, 4, 4
	no := false
	d.Network.RespectRobots = &no
	app, err := CompileCrawl(w.runRoot(cid, rid), rid, d)
	require.NoError(t, err)
	releaseCleanup, err := w.holdProtectionCleanup(context.Background())
	require.NoError(t, err)
	defer releaseCleanup()
	for _, resource := range app.Resources {
		if resource.Type != "crawl_queue" {
			continue
		}
		var params queue.CrawlQueueParams
		require.NoError(t, json.Unmarshal(resource.Parameters, &params))
		q, err := queue.NewCrawlQueue(params)
		require.NoError(t, err)
		for i := 0; i < 18; i++ {
			m, err := types.NewMessage(message.FetcherRequest{URI: fmt.Sprintf("http://blocked.test/%d", i)}, types.FetcherRequestType)
			require.NoError(t, err)
			require.NoError(t, q.Put(m, 0))
		}
		require.NoError(t, q.(interface{ Close() error }).Close())
	}
	w.mu.Lock()
	w.records[cid].Definition = d
	w.records[cid].Expert = &app
	w.records[cid].Runs[0].Definition = d
	w.records[cid].Runs[0].Expert = &app
	require.NoError(t, w.saveLocked())
	w.mu.Unlock()
	_, err = w.protection.Trigger("http://blocked.test/", "synthetic", cid, rid, 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	workspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "id": "resume-blocked-backlog", "action": "resume"})
	require.Eventually(t, func() bool { return allowed.Load() > 5 }, 10*time.Second, 20*time.Millisecond, "blocked deliveries must not hold the frontier refill watermark while cleanup waits")
	require.Zero(t, blocked.Load(), "blocked requests must not reach the proxy")
	require.True(t, w.protection.HasUnfinished())
	detail := workspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid}).(map[string]interface{})
	require.Equal(t, rid, latestRun(detail)["id"])
	require.Equal(t, "running", runtimeState(detail))
	before := allowed.Load()
	require.Eventually(t, func() bool { return allowed.Load() > before+3 }, 5*time.Second, 20*time.Millisecond)
	require.ErrorIs(t, w.protection.Check("http://blocked.test/"), protection.ErrBlocked)
}
