package application

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceNetworkAvailableDuringProtectionCleanup(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	gate := &cleanupTestGate{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(gate.release)
	kind := "atlas_cleanup_test_gate"
	RegisterResource(kind, func(json.RawMessage) (interface{}, error) { return gate, nil }, ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }}, ContentMetadataOnly)
	defer RegisterResource(kind, nil, ContentMetadataOnly)
	w.mu.Lock()
	run := w.records[cid].Runs[0]
	w.mu.Unlock()
	app, err := CompileCrawl(w.runRoot(cid, rid), rid, run.Definition)
	require.NoError(t, err)
	app.Resources = append(app.Resources, config.Resource{Name: "gate", Type: kind, Parameters: json.RawMessage(`{}`)})
	w.mu.Lock()
	w.records[cid].Runs[0].Expert = &app
	require.NoError(t, w.saveLocked())
	w.mu.Unlock()
	root := app.Config.API.OperationsPath + ".report.sqlite"
	s, err := report.Open(root, false)
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	require.NoError(t, s.Discover(ctx, []report.URL{{URI: "http://a.test/"}, {URI: "http://b.test/", Origin: "http://a.test/"}, {URI: "http://blocked.test/", Origin: "http://b.test/"}}))
	for _, host := range []string{"a.test", "b.test", "blocked.test"} {
		require.NoError(t, s.Response(ctx, "http://"+host+"/", 200))
	}
	request := map[string]interface{}{"crawl_id": cid}
	waitGraph := func() map[string]interface{} {
		workspaceCall(t, w, "atlas_generate", request)
		var status map[string]interface{}
		require.Eventually(t, func() bool {
			status = workspaceCall(t, w, "atlas_status", request).(map[string]interface{})
			return status["job"].(map[string]interface{})["state"] != "running"
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, "completed", status["job"].(map[string]interface{})["state"], status)
		return status["snapshot"].(map[string]interface{})
	}
	legacy := waitGraph()
	require.EqualValues(t, 3, legacy["hosts"])
	_, err = w.protection.Trigger("http://blocked.test/", "synthetic", cid, rid, 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	select {
	case <-gate.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup did not reach gate")
	}
	require.True(t, w.protection.HasUnfinished())
	old, err := w.HandleCrawls(ctx, "atlas_search", []byte(`{"crawl_id":"`+cid+`","snapshot":"`+legacy["id"].(string)+`","query":"blocked"}`))
	require.Error(t, err)
	require.Contains(t, err.Error(), "regenerate network")
	require.Nil(t, old)
	snapshot := waitGraph()
	require.EqualValues(t, 2, snapshot["hosts"])
	request["snapshot"] = snapshot["id"]
	request["query"] = "blocked"
	search := workspaceCall(t, w, "atlas_search", request).([]interface{})
	require.Empty(t, search)
	request["query"] = "a.test"
	search = workspaceCall(t, w, "atlas_search", request).([]interface{})
	require.Len(t, search, 1)
	request["bounds"] = []float64{-1, -1, 2, 2}
	request["node_limit"] = 100
	request["edge_limit"] = 100
	view := workspaceCall(t, w, "atlas_view", request).(map[string]interface{})
	require.Len(t, view["nodes"], 2)
	workspaceCall(t, w, "atlas_tile", request)
	// Reaching the report phase must not delete a newly generated, safe graph.
	require.NoError(t, w.cleanupProtectionAtlases(ctx, root))
	status := workspaceCall(t, w, "atlas_status", request).(map[string]interface{})
	require.Equal(t, snapshot["id"], status["snapshot"].(map[string]interface{})["id"])
	require.True(t, w.protection.HasUnfinished())
}

func TestProtectionCleanupPreservesCurrentAtlasGenerator(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	w.mu.Lock()
	run := w.records[cid].Runs[0]
	w.mu.Unlock()
	root := savedRunReportPath(w.runRoot(cid, rid), run)
	s, err := report.Open(root, false)
	require.NoError(t, err)
	defer s.Close()
	s.SetProtection(w.protection)
	require.NoError(t, s.Discover(context.Background(), []report.URL{{URI: "http://a.test/"}, {URI: "http://b.test/", Origin: "http://a.test/"}}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job := &atlasJob{ID: "current-generator", State: "running", ProtectionDigest: w.protection.DestinationDigest(), cancel: cancel, done: make(chan struct{})}
	path := root + ".atlas.sqlite"
	w.mu.Lock()
	w.atlasJobs = map[string]*atlasJob{path: job}
	w.mu.Unlock()
	entered, release := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		o := report.DefaultAtlasOptions()
		o.VisitedOnly = false
		_, err := s.GenerateAtlas(ctx, path, job.ID, o, func(phase string) {
			if phase == "Rendering network overview" {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		})
		w.mu.Lock()
		job.State = "completed"
		w.mu.Unlock()
		close(job.done)
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("generator did not reach raster phase")
	}
	temp := path + "." + job.ID + ".tmp"
	_, err = os.Stat(temp)
	require.NoError(t, err)
	require.NoError(t, w.cleanupProtectionAtlases(context.Background(), root))
	require.NoError(t, ctx.Err(), "current generator must not be cancelled")
	_, err = os.Stat(temp)
	require.NoError(t, err, "active generation files must survive cleanup")
	close(release)
	require.NoError(t, <-result)
	info, err := report.ReadAtlasInfo(context.Background(), path)
	require.NoError(t, err)
	require.Equal(t, job.ID, info.ID)
}
