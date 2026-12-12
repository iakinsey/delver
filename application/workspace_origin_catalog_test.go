package application

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/api"
	"github.com/iakinsey/delver/config"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceNewRunUsesCanonicalOriginFrontier(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<title>Controlled fixture</title><p>Local fixture.</p>")
	}))
	defer site.Close()
	w, err := NewWorkspace(context.Background(), Options{DataDirectory: t.TempDir()})
	require.NoError(t, err)
	defer w.Close()
	d := DefaultCrawlDefinition()
	d.Seeds = []string{site.URL}
	r := createWorkspaceCrawl(t, w, d)
	startWorkspaceCrawl(t, w, r)
	cid := r["id"].(string)
	w.mu.Lock()
	record, slot := w.records[cid], w.slots[cid]
	rid := record.Runs[len(record.Runs)-1].ID
	w.mu.Unlock()
	require.NoError(t, w.withFrontierChunk(context.Background(), record, slot, rid, func(store *frontier.Store) error {
		state, err := store.OriginCatalogStatus(context.Background())
		if err != nil {
			return err
		}
		require.True(t, state.Selected)
		require.True(t, state.Primary)
		require.True(t, state.Compacted)
		return nil
	}))
	require.Equal(t, 4, w.registryVersion)
}

func TestWorkspaceOriginDefaultDoesNotMigrateExistingURLHistory(t *testing.T) {
	w, err := NewWorkspace(context.Background(), Options{DataDirectory: t.TempDir()})
	require.NoError(t, err)
	defer w.Close()
	s, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir()})
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://existing.fixture.test/"}))
	require.NoError(t, w.initializeEmptyOriginCatalog(context.Background(), s))
	state, err := s.OriginCatalogStatus(context.Background())
	require.NoError(t, err)
	require.Zero(t, state.Version)
	require.False(t, state.Selected)
}

func TestWorkspaceOriginMigrationPreservesRunConfigurationAndStaging(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	r := w.records[cid]
	definition, _ := json.Marshal(r.Definition)
	runDefinition, _ := json.Marshal(r.Runs[0].Definition)
	revision := r.Revision
	app, err := prepareRunPipeline(w.runRoot(cid, rid), r.Runs[0])
	require.NoError(t, err)
	var params frontier.StoreParams
	for _, res := range app.Resources {
		if res.Type == "frontier_store" {
			require.NoError(t, json.Unmarshal(res.Parameters, &params))
		}
	}
	s, err := frontier.OpenStore(params)
	require.NoError(t, err)
	for n := 0; n < 32; n++ {
		require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: fmt.Sprintf("http://queued.test/admitted-%d", n)}))
	}
	before, err := s.Counts()
	require.NoError(t, err)
	require.NoError(t, s.Close())
	opID := "origin-migration"
	workspaceCall(t, w, "origin_migrate", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": revision, "id": opID})
	op := waitMaintenance(t, w, cid, opID)
	require.Equal(t, rid, op["run_id"])
	afterDefinition, _ := json.Marshal(r.Definition)
	afterRun, _ := json.Marshal(r.Runs[0].Definition)
	require.Equal(t, definition, afterDefinition)
	require.Equal(t, runDefinition, afterRun)
	require.Equal(t, revision, r.Revision)
	require.Equal(t, rid, r.Runs[0].ID)
	require.Equal(t, "stopped", r.Runs[0].State)
	s, err = frontier.OpenStore(params)
	require.NoError(t, err)
	defer s.Close()
	after, err := s.Counts()
	require.NoError(t, err)
	require.Equal(t, before, after)
	page, err := s.ScanOriginPublicationCandidates(context.Background(), "host_diverse", "", frontier.ScanCursor{}, 128, 4, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 8, page.Cursor.OriginFormat)
	require.Len(t, page.Candidates, 1)
	data, err := os.ReadFile(filepath.Join(w.root, "crawls.json"))
	require.NoError(t, err)
	var envelope struct {
		Version int `json:"schema_version"`
	}
	require.NoError(t, json.Unmarshal(data, &envelope))
	require.Equal(t, 4, envelope.Version)
	backups, err := filepath.Glob(filepath.Join(w.root, "migration-backups/crawls-v3-origin-*.json"))
	require.NoError(t, err)
	require.Len(t, backups, 1)
	// Same operation identity remains idempotent after the format upgrade.
	again := workspaceCall(t, w, "origin_migrate", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": revision, "id": opID}).(map[string]interface{})
	require.Equal(t, "completed", again["state"])
}

func TestFrontierChunkReleasesCrawlLockWhileBorrowingLiveStorage(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	s, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "live-frontier")})
	require.NoError(t, err)
	defer s.Close()
	slot := w.slots[cid]
	control := &runtimeControl{prepared: &preparedApplication{resources: map[string]interface{}{"frontier": s}}}
	slot.supervisor = &Supervisor{runID: rid, control: control}
	defer func() { slot.supervisor = nil }()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- w.withFrontierChunk(context.Background(), w.records[cid], slot, rid, func(actual *frontier.Store) error {
			if actual != s {
				return fmt.Errorf("wrong storage owner")
			}
			close(entered)
			<-release
			return nil
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("storage lease was not acquired")
	}
	if !slot.mu.TryLock() {
		close(release)
		<-done
		t.Fatal("bounded migration callback retained crawl lock")
	}
	slot.mu.Unlock()
	close(release)
	require.NoError(t, <-done)
}

func TestWorkspaceOriginOperationsUseExistingHTTPCommandRoute(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	server, cleanup, err := api.NewServerWithOperations(config.LoadConfig().API, w)
	require.NoError(t, err)
	defer cleanup()
	for _, action := range []string{"origin_migrate", "origin_restore"} {
		payload := map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": w.records[cid].Revision, "action": action, "id": "http-" + action}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		send := func(body []byte) api.APIResponse {
			response := httptest.NewRecorder()
			server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/crawls/command", bytes.NewReader(body)))
			var result api.APIResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			return result
		}
		result := send(raw)
		require.True(t, result.Success, "%+v", result)
		waitMaintenance(t, w, cid, "http-"+action)
		require.True(t, send(raw).Success, "command replay must be idempotent")
		payload["id"] = "stale-" + action
		payload["revision"] = uint64(0)
		stale, err := json.Marshal(payload)
		require.NoError(t, err)
		require.False(t, send(stale).Success, "stale revisions must be rejected")
	}
}
