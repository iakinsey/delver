package application

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestLegacyRestorationRejectsUnrestoredExpandedSettings(t *testing.T) {
	d := DefaultCrawlDefinition()
	d.Traps.Expanded = trap.ExpandedDefault()
	var w Workspace
	err := w.executeNativeOriginRestore(context.Background(), nil, nil, nil, maintenanceRequest{}, CrawlRun{Definition: d})
	require.ErrorContains(t, err, "disable expanded detection")
	d.Traps.Expanded.Enabled = false
	d.Strategy = "trap_survey"
	err = w.executeNativeOriginRestore(context.Background(), nil, nil, nil, maintenanceRequest{}, CrawlRun{Definition: d})
	require.ErrorContains(t, err, "legacy traversal")
}

func TestWorkspaceOriginRestoreKeepsCurrentRunAndRegistry(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	r := w.records[cid]
	revision := r.Revision
	definition, _ := json.Marshal(r.Definition)
	runDefinition, _ := json.Marshal(r.Runs[0].Definition)
	workspaceCall(t, w, "origin_migrate", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": revision, "id": "prepare-origin"})
	waitMaintenance(t, w, cid, "prepare-origin")
	app, err := prepareRunPipeline(w.runRoot(cid, rid), r.Runs[0])
	require.NoError(t, err)
	var params frontier.StoreParams
	for _, resource := range app.Resources {
		if resource.Type == "frontier_store" {
			require.NoError(t, json.Unmarshal(resource.Parameters, &params))
		}
	}
	s, err := frontier.OpenStore(params)
	require.NoError(t, err)
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://after-activation.test/"}))
	before, err := s.Counts()
	require.NoError(t, err)
	require.NoError(t, s.Close())
	workspaceCall(t, w, "origin_restore", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": revision, "id": "restore-origin"})
	waitMaintenance(t, w, cid, "restore-origin")
	afterDefinition, _ := json.Marshal(r.Definition)
	afterRunDefinition, _ := json.Marshal(r.Runs[0].Definition)
	require.Equal(t, definition, afterDefinition)
	require.Equal(t, runDefinition, afterRunDefinition)
	require.Equal(t, rid, r.Runs[0].ID)
	require.Equal(t, revision, r.Revision)
	require.Equal(t, "stopped", r.Runs[0].State)
	s, err = frontier.OpenStore(params)
	require.NoError(t, err)
	defer s.Close()
	after, err := s.Counts()
	require.NoError(t, err)
	require.Equal(t, before, after)
	state, err := s.OriginCatalogStatus(context.Background())
	require.NoError(t, err)
	require.Zero(t, state.Version)
	rows, err := s.Candidates(context.Background(), "breadth_first", "", 128)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "http://after-activation.test/", rows[0].Request.URI)
	raw, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
	require.NoError(t, err)
	var registry struct {
		Version int `json:"schema_version"`
	}
	require.NoError(t, json.Unmarshal(raw, &registry))
	require.Equal(t, 3, registry.Version)
	again := workspaceCall(t, w, "origin_restore", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": revision, "id": "restore-origin"}).(map[string]interface{})
	require.Equal(t, "completed", again["state"])
}

func TestWorkspaceOriginFormatLeaseCancellation(t *testing.T) {
	w, _, _ := maintenanceFixture(t)
	release, err := w.acquireOriginFormat(context.Background())
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = w.acquireOriginFormat(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestWorkspaceOriginRestorePreservesKnownNativeRegistryFormat(t *testing.T) {
	w, _, _ := maintenanceFixture(t)
	w.mu.Lock()
	w.registryVersion = 6
	require.NoError(t, w.saveLocked())
	w.mu.Unlock()
	require.NoError(t, w.restoreOriginRegistryIfCompatible(context.Background()))
	w.mu.Lock()
	version := w.registryVersion
	w.mu.Unlock()
	require.Equal(t, 6, version)
}

func TestWorkspaceOriginRestorePreservesIndependentClockFormat(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	workspaceCall(t, w, "origin_migrate", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "origin-before-clock"})
	waitMaintenance(t, w, cid, "origin-before-clock")
	w.mu.Lock()
	w.registryVersion = 5
	w.records[cid].Runs[0].Elapsed = 9007199254740993
	w.clocks = map[string]runClock{cid: {Run: rid, Elapsed: 9007199254740993}}
	require.NoError(t, w.saveRunClocksLocked())
	w.mu.Unlock()
	workspaceCall(t, w, "origin_restore", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "restore-with-clock"})
	waitMaintenance(t, w, cid, "restore-with-clock")
	w.mu.Lock()
	require.Equal(t, 5, w.registryVersion)
	require.Equal(t, int64(9007199254740993), w.records[cid].Runs[0].Elapsed)
	w.mu.Unlock()
	raw, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
	require.NoError(t, err)
	reloaded := &Workspace{root: w.root}
	require.NoError(t, reloaded.loadRegistry(raw))
	require.NoError(t, reloaded.loadRunClocks())
	require.Equal(t, 5, reloaded.registryVersion)
	require.Equal(t, int64(9007199254740993), reloaded.records[cid].Runs[0].Elapsed)
	require.Equal(t, rid, reloaded.records[cid].Runs[0].ID)
}

func TestWorkspaceOriginTransitionsDoNotBlockOtherCrawlsOrRemoveActiveFence(t *testing.T) {
	w, _, _ := maintenanceFixture(t)
	require.NoError(t, w.fenceOriginCatalogFormat())
	a, err := w.acquireOriginFormat(context.Background())
	require.NoError(t, err)
	defer a()
	b, err := w.acquireOriginFormat(context.Background())
	require.NoError(t, err)
	defer b()
	require.NoError(t, w.restoreOriginRegistryIfCompatible(context.Background()))
	w.mu.Lock()
	require.Equal(t, 4, w.registryVersion)
	require.Equal(t, 2, w.originFormatActive)
	w.mu.Unlock()
	a()
	a()
	b()
	require.NoError(t, w.restoreOriginRegistryIfCompatible(context.Background()))
	w.mu.Lock()
	defer w.mu.Unlock()
	require.Equal(t, 3, w.registryVersion)
	require.Zero(t, w.originFormatActive)
}

func TestWorkspaceOriginRestoreRejectsRunningRun(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	w.mu.Lock()
	beforeVersion := w.registryVersion
	w.records[cid].Runs[0].State = "running"
	w.mu.Unlock()
	workspaceCall(t, w, "origin_restore", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "running-restore"})
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, op := range w.records[cid].Operations {
			if op.ID == "running-restore" {
				return op.State == "failed"
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	require.Equal(t, beforeVersion, w.registryVersion)
	require.Equal(t, "running", w.records[cid].Runs[0].State)
}
