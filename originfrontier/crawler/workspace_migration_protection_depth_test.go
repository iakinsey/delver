package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

// Migration must freeze incoming-link propagation before sanitizing the graph.
func TestWorkspaceMigrationCapturesPendingPurgeDepthBeforeDeletingGraph(t *testing.T) {
	RegisterNative()
	ctx := context.Background()
	root := t.TempDir()
	options := application.Options{DataDirectory: root, MaintenanceOnly: true}
	w, err := application.NewWorkspace(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	d := application.DefaultCrawlDefinition()
	d.Seeds = []string{"https://unrelated.test/"}
	created := migrationWorkspaceCall(t, w, "create", map[string]interface{}{"definition": d})
	cid := created["id"].(string)
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "crawls.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var registry map[string]json.RawMessage
	if err = json.Unmarshal(raw, &registry); err != nil {
		t.Fatal(err)
	}
	var crawls map[string]application.CrawlRecord
	if err = json.Unmarshal(registry["crawls"], &crawls); err != nil {
		t.Fatal(err)
	}
	const rid = "depth-migration-run"
	record := crawls[cid]
	record.Runs = []application.CrawlRun{{ID: rid, Version: 1, State: "stopped", Desired: "stopped", Definition: d}}
	crawls[cid] = record
	registry["crawls"], _ = json.Marshal(crawls)
	raw, _ = json.Marshal(registry)
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	runRoot := filepath.Join(root, "crawls", cid, "runs", rid)
	source, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(runRoot, "frontier"), Retention: d.Retention})
	if err != nil {
		t.Fatal(err)
	}
	if err = source.Close(); err != nil {
		t.Fatal(err)
	}
	ledger, err := report.Open(filepath.Join(runRoot, "state.json.report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.Discover(ctx, []report.URL{
		{URI: "https://restricted.test/", Origin: "https://referrer.test/"},
		{URI: "https://referrer.test/", Origin: "https://ancestor.test/"},
		{URI: "https://outgoing.test/", Origin: "https://restricted.test/"},
	}); err != nil {
		t.Fatal(err)
	}
	if err = ledger.Close(); err != nil {
		t.Fatal(err)
	}
	policy, err := protection.Open(filepath.Join(root, "protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	incident, err := policy.Trigger("https://restricted.test/", "synthetic", cid, rid, 2)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err = policy.Close(); err != nil {
		t.Fatal(err)
	}
	w, err = application.NewWorkspace(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	migrationWorkspaceCall(t, w, "command", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": created["revision"], "id": "depth-migrate", "action": "frontier_migrate"})
	deadline := time.Now().Add(30 * time.Second)
	completed := false
	for time.Now().Before(deadline) {
		for _, value := range migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid}) {
			op := value.(map[string]interface{})
			if op["id"] == "depth-migrate" {
				if op["state"] == "failed" {
					t.Fatal(op)
				}
				completed = op["state"] == "completed"
			}
		}
		if completed {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !completed {
		t.Fatal("migration did not complete")
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	policy, err = protection.Open(filepath.Join(root, "protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	for _, current := range policy.Incidents() {
		if current.ID != incident.ID {
			continue
		}
		distances := map[string]int{}
		for _, target := range current.Targets {
			distances[target.Site] = target.Distance
		}
		if current.Progress["targets"] != "captured" || len(distances) != 3 || distances["referrer.test"] != 1 || distances["ancestor.test"] != 2 {
			t.Fatalf("migration lost incoming purge targets: progress=%v targets=%v", current.Progress, distances)
		}
		return
	}
	t.Fatal("incident disappeared")
}
