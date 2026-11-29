//go:build linux

package application

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"
	"github.com/stretchr/testify/require"
)

func retainedResultHandles(t *testing.T, path string, original os.FileInfo) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	count := 0
	for _, entry := range entries {
		fd := filepath.Join("/proc/self/fd", entry.Name())
		target, err := os.Readlink(fd)
		if err != nil || !strings.HasPrefix(target, path) || !strings.HasSuffix(target, " (deleted)") {
			continue
		}
		info, err := os.Stat(fd)
		if err == nil && os.SameFile(original, info) {
			count++
		}
	}
	return count
}

type firstRefreshFailure struct {
	worker.Worker
	called atomic.Bool
}

func (w *firstRefreshFailure) RefreshHistory() error {
	if !w.called.Swap(true) {
		return fmt.Errorf("synthetic refresh failure")
	}
	return w.Worker.(interface{ RefreshHistory() error }).RefreshHistory()
}

func TestTextRemovalReleasesPausedResultHandles(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "compressed"}[compressed], func(t *testing.T) {
			t.Run("success", func(t *testing.T) { testPausedResultHandleRemoval(t, false, compressed) })
			t.Run("failed-refresh-and-retry", func(t *testing.T) { testPausedResultHandleRemoval(t, true, compressed) })
		})
	}
}

func testPausedResultHandleRemoval(t *testing.T, failRefresh, compressed bool) {
	w, cid, rid := maintenanceFixture(t)
	run := w.records[cid].Runs[0]
	path, err := resultPath(run, w.runRoot(cid, rid))
	require.NoError(t, err)
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/one"}}, Features: map[string]interface{}{"text": "ordinary synthetic historical body", "ngram": []string{"synthetic body"}, "title": "Metadata"}}
	envelope, err := types.NewMessage(analysis, types.CompositeAnalysisType)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(mustContentJSON(t, envelope), '\n'), 0600))
	if compressed {
		require.NoError(t, history.Convert(context.Background(), path, history.Options{}, nil))
	}
	original, err := os.Stat(path)
	require.NoError(t, err)
	sink, err := worker.NewJSONLWorker(worker.JSONLParams{Path: path})
	require.NoError(t, err)
	t.Cleanup(sink.OnComplete)
	var wrapped worker.Worker = sink
	if failRefresh {
		wrapped = &firstRefreshFailure{Worker: sink}
	}
	protected := worker.Protect(wrapped, w.protection, true, worker.ContentOptions{Repeated: repetition.Default(), CrawlID: cid, RunID: rid})
	manager := worker.NewWorkerManager(protected, nil, nil)
	prepared := &preparedApplication{app: config.Application{Workers: []config.Worker{{Name: "results", Type: "jsonl_sink"}}}, workers: map[string]worker.WorkerManager{"results": manager}}
	w.mu.Lock()
	w.records[cid].Runs[0].State = "paused"
	w.records[cid].Runs[0].Desired = "paused"
	slot := w.slots[cid]
	w.mu.Unlock()
	slot.mu.Lock()
	slot.supervisor = &Supervisor{ctx: context.Background(), runID: rid, status: "paused", state: executionState{Desired: "paused"}, control: &runtimeControl{initialPaused: true, prepared: prepared}}
	slot.mu.Unlock()
	workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "prepare-open-writer"})
	waitMaintenance(t, w, cid, "prepare-open-writer")
	workspaceCall(t, w, "text_remove", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "remove-open-writer", "preparation": "prepare-open-writer", "confirm": true, "inventory_complete": true})
	if failRefresh {
		require.Eventually(t, func() bool {
			operations := workspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid}).(map[string]interface{})
			for _, raw := range operations {
				op := raw.(map[string]interface{})
				if op["id"] == "remove-open-writer" && op["state"] == "failed" {
					require.Contains(t, op["error"], "synthetic refresh failure")
					require.False(t, op["maintenance"].(map[string]interface{})["complete"].(bool))
					return true
				}
			}
			return false
		}, 3*time.Second, 10*time.Millisecond)
		require.Equal(t, 1, retainedResultHandles(t, path, original))
		workspaceCall(t, w, "text_remove", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "retry-open-writer", "preparation": "prepare-open-writer", "confirm": true, "inventory_complete": true})
		waitMaintenance(t, w, cid, "retry-open-writer")
	} else {
		waitMaintenance(t, w, cid, "remove-open-writer")
	}
	require.Zero(t, retainedResultHandles(t, path, original), "completed cleanup must release the original inode while the run remains paused")
	w.mu.Lock()
	actualID, actualState := w.records[cid].Runs[0].ID, w.records[cid].Runs[0].State
	w.mu.Unlock()
	require.Equal(t, rid, actualID)
	require.Equal(t, "paused", actualState)
	analysis.URI = "http://fixture.test/two"
	analysis.Features["text"] = "ordinary synthetic subsequent body"
	envelope, err = types.NewMessage(analysis, types.CompositeAnalysisType)
	require.NoError(t, err)
	_, err = protected.OnMessage(envelope)
	require.NoError(t, err)
	reader, err := history.Open(path)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, reader.Close())
	require.NoError(t, err)
	require.NotContains(t, string(data), "ordinary synthetic historical body")
	require.NotContains(t, string(data), "ordinary synthetic subsequent body")
	require.NotContains(t, string(data), `"ngram"`)
	require.Contains(t, string(data), "http://fixture.test/two")
	require.Equal(t, 2, strings.Count(string(data), "\n"), "rewriting and refreshing must preserve both deliveries")
}

func TestPreparedRetentionRemovalSurvivesWorkspaceRestart(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	run := w.records[cid].Runs[0]
	path, err := resultPath(run, w.runRoot(cid, rid))
	require.NoError(t, err)
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/restart", RequestID: "retention-restart-delivery"}}, Features: map[string]interface{}{"text": "ordinary synthetic restart body", "ngram": []string{"restart body"}, "title": "Restart metadata"}}
	envelope, err := types.NewMessage(analysis, types.CompositeAnalysisType)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(mustContentJSON(t, envelope), '\n'), 0600))
	app, err := prepareRunPipeline(w.runRoot(cid, rid), run)
	require.NoError(t, err)
	var results queue.FileQueueParams
	for _, resource := range app.Resources {
		if resource.Name == "results" {
			require.NoError(t, json.Unmarshal(resource.Parameters, &results))
		}
	}
	require.NotEmpty(t, results.Path)
	legacyQueue := queue.NewFileQueue(results)
	require.NoError(t, legacyQueue.Prepare())
	require.NoError(t, legacyQueue.Put(envelope, 0))
	require.NoError(t, legacyQueue.Stop())
	workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "prepare-restart"})
	waitMaintenance(t, w, cid, "prepare-restart")
	options := w.options
	require.NoError(t, w.Close())
	reopened, err := NewWorkspace(context.Background(), options)
	require.NoError(t, err)
	t.Cleanup(func() { reopened.Close() })
	workspaceCall(t, reopened, "text_remove", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "remove-after-restart", "preparation": "prepare-restart", "confirm": true, "inventory_complete": true})
	waitMaintenance(t, reopened, cid, "remove-after-restart")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), "ordinary synthetic restart body")
	require.NotContains(t, string(data), `"ngram"`)
	visited := 0
	require.NoError(t, queue.WalkStoredFiles(context.Background(), results.Path, func(path string, _ os.FileInfo) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		require.NotContains(t, string(data), "ordinary synthetic restart body")
		require.NotContains(t, string(data), `"ngram"`)
		require.Contains(t, string(data), "Restart metadata")
		visited++
		return nil
	}))
	require.Equal(t, 1, visited, "the queued delivery must remain available after cleanup")
	require.Equal(t, rid, reopened.records[cid].Runs[0].ID)
}
