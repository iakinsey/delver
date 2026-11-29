package application

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/config"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkspaceAtlasLifecycleAndStoredSnapshot(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/html")
		fmt.Fprint(rw, `<a href="http://b.atlas.test/page">B</a>`)
	}))
	defer proxy.Close()
	options := Options{DataDirectory: t.TempDir()}
	w, e := NewWorkspace(context.Background(), options)
	require.NoError(t, e)
	defer func() { w.Close() }()
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"http://a.atlas.test/root"}
	d.Scope = "open_web"
	d.Proxy.Mode = "http"
	d.Proxy.URL = proxy.URL
	no := false
	d.Network.RespectRobots = &no
	d.Termination.WhenDrained = true
	d.RequestDelay = "0s"
	r := createWorkspaceCrawl(t, w, d)
	id := r["id"].(string)
	raw, e := w.HandleCrawls(context.Background(), "atlas_generate", []byte(`{"crawl_id":"`+id+`"}`))
	require.Error(t, e)
	require.Nil(t, raw)
	startWorkspaceCrawl(t, w, r)
	waitWorkspace(t, w, id, func(v map[string]interface{}) bool { return latestRun(v)["state"] == "completed" })
	request := map[string]interface{}{"crawl_id": id}
	job := workspaceCall(t, w, "atlas_generate", request).(map[string]interface{})
	require.Equal(t, "running", job["state"])
	var status map[string]interface{}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status = workspaceCall(t, w, "atlas_status", request).(map[string]interface{})
		if status["job"].(map[string]interface{})["state"] != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, "completed", status["job"].(map[string]interface{})["state"])
	snap := status["snapshot"].(map[string]interface{})
	require.EqualValues(t, 2, snap["hosts"])
	filteredRequest := map[string]interface{}{"crawl_id": id, "hide_traps": true}
	workspaceCall(t, w, "atlas_generate", filteredRequest)
	var filtered map[string]interface{}
	require.Eventually(t, func() bool {
		st := workspaceCall(t, w, "atlas_status", filteredRequest).(map[string]interface{})
		if st["job"].(map[string]interface{})["state"] != "completed" {
			return false
		}
		filtered = st["snapshot"].(map[string]interface{})
		return true
	}, 5*time.Second, 10*time.Millisecond)
	require.NotEqual(t, snap["id"], filtered["id"])
	require.NoError(t, w.Close())
	w, e = NewWorkspace(context.Background(), options)
	require.NoError(t, e)
	status = workspaceCall(t, w, "atlas_status", request).(map[string]interface{})
	require.Equal(t, snap["id"], status["snapshot"].(map[string]interface{})["id"])
	filteredStatus := workspaceCall(t, w, "atlas_status", filteredRequest).(map[string]interface{})
	require.Equal(t, filtered["id"], filteredStatus["snapshot"].(map[string]interface{})["id"])
	frame := workspaceCall(t, w, "atlas_view", map[string]interface{}{"crawl_id": id, "snapshot": snap["id"], "bounds": []float64{-1, -1, 2, 2}, "node_limit": 100, "edge_limit": 100}).(map[string]interface{})
	require.Len(t, frame["nodes"], 2)
	workspaceCall(t, w, "atlas_generate", request)
	require.Eventually(t, func() bool {
		st := workspaceCall(t, w, "atlas_status", request).(map[string]interface{})
		return st["job"].(map[string]interface{})["state"] == "completed"
	}, 5*time.Second, 10*time.Millisecond)
	current := workspaceCall(t, w, "detail", request).(map[string]interface{})
	artifact := filepath.Join(w.runRoot(id, latestRun(current)["id"].(string)), "state.json.report.sqlite.atlas.sqlite")
	_, e = os.Stat(artifact)
	require.NoError(t, e)
	_, e = deleteRequest(t, w, current, true)
	require.NoError(t, e)
	waitDeleted(t, w, id)
	_, e = os.Stat(artifact)
	require.True(t, os.IsNotExist(e))
	_, e = os.Stat(artifact + filteredAtlasSuffix)
	require.True(t, os.IsNotExist(e))
	w.mu.Lock()
	remaining := len(w.atlasJobs)
	w.mu.Unlock()
	require.Zero(t, remaining)

}

func TestAtlasSavedRunPathDoesNotCompileConfiguration(t *testing.T) {
	root := filepath.Join(t.TempDir(), "run")
	for _, legacy := range []bool{false, true} {
		run := CrawlRun{ID: "run", Definition: DefaultCrawlDefinition(), Legacy: legacy}
		prepared, err := prepareRunPipeline(root, run)
		require.NoError(t, err)
		require.Equal(t, prepared.Config.API.OperationsPath+".report.sqlite", savedRunReportPath(root, run))
		custom := config.Application{}
		custom.Config.API.OperationsPath = filepath.Join(root, "custom-state.json")
		run.Expert = &custom
		// Even unsupported historical worker definitions can read a stored snapshot.
		require.Equal(t, custom.Config.API.OperationsPath+".report.sqlite", savedRunReportPath(root, run))
	}
}

func TestWorkspaceAtlasReadsDoNotPrepareHistoricalWorkers(t *testing.T) {
	w, err := NewWorkspace(context.Background(), Options{DataDirectory: t.TempDir()})
	require.NoError(t, err)
	defer w.Close()
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"http://fixture.invalid/"}
	created := createWorkspaceCrawl(t, w, d)
	id := created["id"].(string)
	w.mu.Lock()
	record := w.records[id]
	invalid := d
	invalid.Seeds = []string{"not a URL"}
	record.Runs = []CrawlRun{{ID: "historical", Definition: invalid, State: "stopped"}}
	w.mu.Unlock()
	// Configuration may no longer compile under the current worker registry;
	// reading existing graph status still needs only the stored run's path.
	result := workspaceCall(t, w, "atlas_status", map[string]interface{}{"crawl_id": id, "run_id": "historical"}).(map[string]interface{})
	require.Nil(t, result["snapshot"])
	custom := config.Application{}
	custom.Config.API.OperationsPath = filepath.Join(t.TempDir(), "legacy-state")
	w.mu.Lock()
	record.Runs[0].Expert = &custom
	record.Runs[0].Legacy = true
	w.mu.Unlock()
	result = workspaceCall(t, w, "atlas_status", map[string]interface{}{"crawl_id": id, "run_id": "historical"}).(map[string]interface{})
	require.Nil(t, result["snapshot"])
	_, err = w.HandleCrawls(context.Background(), "atlas_status", []byte(`{"crawl_id":"`+id+`","run_id":"missing"}`))
	require.Error(t, err)
}
