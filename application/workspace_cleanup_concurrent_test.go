package application

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type cleanupTestGate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (*cleanupTestGate) SetProtection(*protection.Policy) {}
func (g *cleanupTestGate) PurgeMatching(ctx context.Context, _ func(string) bool) error {
	g.once.Do(func() { close(g.entered) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.release:
		return nil
	}
}
func (*cleanupTestGate) VerifyNoMatches(ctx context.Context, _ func(string) bool) error {
	return ctx.Err()
}

func TestProtectionCleanupKeepsUnrelatedCrawlRunning(t *testing.T) {
	for _, action := range []string{"continue", "pause", "stop", "restart"} {
		t.Run(action, func(t *testing.T) {
			var hits atomic.Int64
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := hits.Add(1)
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprintf(w, "<title>Fixture %d</title><a href=\"http://%s/page/%d\">next</a>", n, r.Host, n)
			}))
			defer proxy.Close()
			w, cid, rid := maintenanceFixture(t)
			gate := &cleanupTestGate{entered: make(chan struct{}), release: make(chan struct{})}
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(gate.release) }) }
			defer release()
			kind := "cleanup_live_test_gate"
			RegisterResource(kind, func(json.RawMessage) (interface{}, error) { return gate, nil }, ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }}, ContentMetadataOnly)
			defer RegisterResource(kind, nil, ContentMetadataOnly)
			d := DefaultCrawlDefinition()
			d.Seeds = []string{"http://allowed.test/"}
			d.Proxy = ProxySettings{Mode: "http", URL: proxy.URL}
			d.Scope = "open_web"
			d.RequestDelay = "0s"
			d.MaxDepth = 100000
			d.Fetch.Mode = "fixed"
			d.Fetch.Concurrency = 4
			d.Fetch.Minimum = 4
			d.Fetch.Maximum = 4
			no := false
			d.Network.RespectRobots = &no
			app, e := CompileCrawl(w.runRoot(cid, rid), rid, d)
			require.NoError(t, e)
			app.Resources = append(app.Resources, config.Resource{Name: "gate", Type: kind, Parameters: json.RawMessage(`{}`)})
			w.mu.Lock()
			w.records[cid].Definition = d
			w.records[cid].Expert = &app
			w.records[cid].Runs[0].Definition = d
			w.records[cid].Runs[0].Expert = &app
			require.NoError(t, w.saveLocked())
			w.mu.Unlock()
			workspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "id": "start-existing", "action": "resume"})
			waitWorkspace(t, w, cid, func(v map[string]interface{}) bool { return runtimeState(v) == "running" })
			require.Eventually(t, func() bool { return hits.Load() > 5 }, 8*time.Second, 10*time.Millisecond)
			other := d
			other.Name = "Unrelated crawl"
			other.Seeds = []string{"http://other.test/"}
			otherRecord := createWorkspaceCrawl(t, w, other)
			startWorkspaceCrawl(t, w, otherRecord)
			otherID := otherRecord["id"].(string)
			_, e = w.protection.Trigger("http://blocked.test/", "harmless-synthetic", cid, rid, 0)
			require.ErrorIs(t, e, protection.ErrBlocked)
			select {
			case <-gate.entered:
			case <-time.After(10 * time.Second):
				t.Fatalf("cleanup did not reach gate: %+v", w.protection.Incidents())
			}
			before := workspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid}).(map[string]interface{})
			beforeSaved := before["runtime"].(map[string]interface{})["runtime"].(map[string]interface{})["workers"].(map[string]interface{})["save"].(map[string]interface{})["processed"].(float64)
			beforeFetch := before["runtime"].(map[string]interface{})["runtime"].(map[string]interface{})["fetch"].(map[string]interface{})["totals"].(map[string]interface{})["html"].(float64)
			require.Equal(t, "running", runtimeState(before))
			cleanup := before["cleanup"].([]interface{})
			require.NotEmpty(t, cleanup)
			require.Equal(t, "running", cleanup[0].(map[string]interface{})["state"])
			require.Eventually(t, func() bool {
				detail := workspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid}).(map[string]interface{})
				rt := detail["runtime"].(map[string]interface{})["runtime"].(map[string]interface{})
				for _, v := range rt["workers"].(map[string]interface{}) {
					if v.(map[string]interface{})["paused"].(bool) {
						return false
					}
				}
				return rt["fetch"].(map[string]interface{})["totals"].(map[string]interface{})["html"].(float64) >= beforeFetch+5 && rt["workers"].(map[string]interface{})["save"].(map[string]interface{})["processed"].(float64) >= beforeSaved+5
			}, 8*time.Second, 20*time.Millisecond, "unrelated fetching/extraction/results must progress while cleanup is blocked")
			otherBefore := workspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": otherID}).(map[string]interface{})["runtime"].(map[string]interface{})["runtime"].(map[string]interface{})["workers"].(map[string]interface{})["save"].(map[string]interface{})["processed"].(float64)
			require.Eventually(t, func() bool {
				return workspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": otherID}).(map[string]interface{})["runtime"].(map[string]interface{})["runtime"].(map[string]interface{})["workers"].(map[string]interface{})["save"].(map[string]interface{})["processed"].(float64) > otherBefore+3
			}, 8*time.Second, 20*time.Millisecond)
			if action == "restart" {
				options := w.options
				require.NoError(t, w.Close())
				release()
				w, e = NewWorkspace(context.Background(), options)
				require.NoError(t, e)
				defer w.Close()
				waitWorkspace(t, w, cid, func(v map[string]interface{}) bool { return runtimeState(v) == "running" })
				require.Eventually(t, func() bool { return len(w.protection.Pending()) == 0 }, 10*time.Second, 20*time.Millisecond)
			} else if action != "continue" {
				workspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "id": "during-cleanup-" + action, "action": action})
				expected := map[string]string{"pause": "paused", "stop": "stopped"}[action]
				waitWorkspace(t, w, cid, func(v map[string]interface{}) bool { return runtimeState(v) == expected })
				release()
				require.Eventually(t, func() bool { return len(w.protection.Pending()) == 0 }, 10*time.Second, 20*time.Millisecond)
				require.Equal(t, expected, runtimeState(workspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid}).(map[string]interface{})), "cleanup must never resume an explicitly paused/stopped crawl")
			} else {
				release()
				require.Eventually(t, func() bool { return len(w.protection.Pending()) == 0 }, 10*time.Second, 20*time.Millisecond)
			}
			w.mu.Lock()
			require.Len(t, w.records[cid].Runs, 1)
			require.Equal(t, rid, w.records[cid].Runs[0].ID)
			w.mu.Unlock()
			latest := w.protection.Incidents()
			require.Len(t, latest, 1)
			require.Equal(t, "completed", latest[0].State, latest[0].Error)
			require.ErrorIs(t, w.protection.Check("http://blocked.test/"), protection.ErrBlocked)
			require.NoError(t, w.protection.Check("http://allowed.test/"))
		})
	}
}
