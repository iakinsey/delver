package crawler

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iakinsey/delver/application"
)

func TestWorkspaceNativeStorageAuditAndLegacyReclaimPreserveCompletedRun(t *testing.T) {
	RegisterNative()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<title>Controlled storage fixture</title>")
	}))
	defer server.Close()
	ctx := context.Background()
	w, err := application.NewWorkspace(ctx, application.Options{DataDirectory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	d := application.DefaultCrawlDefinition()
	d.Seeds = []string{server.URL + "/"}
	d.Termination.WhenDrained = true
	d.Fetch.Mode = "fixed"
	d.Fetch.Concurrency = 2
	d.Traps.Enabled = false
	d.RepeatedPages.Mode = "off"
	no := false
	d.Network.RespectRobots = &no
	created := migrationWorkspaceCall(t, w, "create", map[string]interface{}{"definition": d})
	cid := created["id"].(string)
	migrationWorkspaceCall(t, w, "activate", map[string]interface{}{"crawl_id": cid, "revision": created["revision"], "id": "start-native-storage"})
	var detail map[string]interface{}
	var rid string
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		detail = migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
		if runs, ok := detail["runs"].([]interface{}); ok && len(runs) > 0 {
			run := runs[0].(map[string]interface{})
			if run["state"] == "failed" {
				t.Fatal(detail)
			}
			if run["state"] == "completed" {
				rid = run["id"].(string)
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if rid == "" {
		t.Fatal("native storage fixture did not complete", detail)
	}
	definition, _ := json.Marshal(detail["definition"])
	var output bytes.Buffer
	if err = w.StreamStorageAudit(ctx, cid, rid, "native-storage-audit", uint64(detail["revision"].(float64)), &output); err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(output.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	decoder := json.NewDecoder(reader)
	var header, summary map[string]interface{}
	if err = decoder.Decode(&header); err != nil || header["format"] != float64(2) {
		t.Fatal(header, err)
	}
	if err = decoder.Decode(&summary); err != nil || summary["complete"] != true || summary["live_keys"].(float64) < 1 {
		t.Fatal(summary, err)
	}
	storage := migrationWorkspaceCall(t, w, "storage_status", map[string]interface{}{"crawl_id": cid, "run_id": rid})
	if storage["backend"] != application.OriginFrontierBackend || storage["legacy_storage"].(map[string]interface{})["present"] != false {
		t.Fatal(storage)
	}
	detail = migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
	migrationWorkspaceCall(t, w, "storage_reclaim", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": detail["revision"], "id": "native-no-legacy-reclaim"})
	complete := false
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ops := migrationWorkspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid})
		for _, raw := range ops {
			op := raw.(map[string]interface{})
			if op["action"] != "storage_reclaim" {
				continue
			}
			if op["state"] == "failed" {
				t.Fatal(op)
			}
			if op["state"] == "completed" {
				if op["maintenance"].(map[string]interface{})["phase"] != "no_legacy_storage" {
					t.Fatal(op)
				}
				complete = true
			}
		}
		if complete {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !complete {
		t.Fatal("native no-legacy maintenance did not settle")
	}
	after := migrationWorkspaceCall(t, w, "detail", map[string]interface{}{"crawl_id": cid})
	encoded, _ := json.Marshal(after["definition"])
	if !bytes.Equal(definition, encoded) || after["runs"].([]interface{})[0].(map[string]interface{})["id"] != rid {
		t.Fatal("storage operation changed crawl configuration or run identity")
	}
}
