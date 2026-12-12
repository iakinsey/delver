package application

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func maintenanceFixture(t *testing.T) (*Workspace, string, string) {
	t.Helper()
	w, e := NewWorkspace(context.Background(), Options{DataDirectory: t.TempDir()})
	require.NoError(t, e)
	t.Cleanup(func() { w.Close() })
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"http://seed.test/"}
	record := createWorkspaceCrawl(t, w, d)
	id := record["id"].(string)
	rid := "maintenance-fixture"
	app, e := CompileCrawl(w.runRoot(id, rid), rid, d)
	require.NoError(t, e)
	for _, r := range app.Resources {
		if r.Type == "frontier_store" {
			var p frontier.StoreParams
			require.NoError(t, json.Unmarshal(r.Parameters, &p))
			s, e := frontier.OpenStore(p)
			require.NoError(t, e)
			requests := []message.FetcherRequest{{URI: "http://queued.test/one"}, {URI: "http://queued.test/one"}, {URI: "http://queued.test/two", Origin: "http://source.test/"}}
			require.NoError(t, s.StageDiscovery(context.Background(), "fixture-delivery", requests))
			require.NoError(t, s.Close())
		}
	}
	w.mu.Lock()
	w.records[id].Runs = []CrawlRun{{ID: rid, Definition: d, State: "stopped", Desired: "stopped"}}
	require.NoError(t, w.saveLocked())
	w.mu.Unlock()
	return w, id, rid
}
func waitMaintenance(t *testing.T, w *Workspace, cid, id string) map[string]interface{} {
	t.Helper()
	var found map[string]interface{}
	require.Eventually(t, func() bool {
		ops := workspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid}).(map[string]interface{})
		for _, raw := range ops {
			op := raw.(map[string]interface{})
			if op["id"] == id {
				found = op
				return op["state"] == "completed" || op["state"] == "failed"
			}
		}
		return false
	}, 15*time.Second, 20*time.Millisecond)
	require.Equal(t, "completed", found["state"], found)
	return found
}
func TestProtectionReassessmentUsesStoredContentAndIndependentEvidence(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprint(compressed), func(t *testing.T) {
			w, cid, rid := maintenanceFixture(t)
			rule := protection.Rule{ID: "harmless-context", Enabled: true, Mode: "context", Version: 2, Groups: [][]string{{"juniorfixture"}, {"intimatefixture"}, {"catalogfixture"}}, WindowTokens: 32, Exclusions: []string{"prevention"}}
			require.NoError(t, w.protection.Update(w.protection.Configuration().Revision, nil, []protection.Rule{rule}))
			run := w.records[cid].Runs[0]
			path, e := resultPath(run, w.runRoot(cid, rid))
			require.NoError(t, e)
			sink, e := history.NewWriter(path, history.Options{})
			require.NoError(t, e)
			ledger, e := report.Open(savedRunReportPath(w.runRoot(cid, rid), run), false)
			require.NoError(t, e)
			for i, host := range []string{"root.test", "related.test", "good.test", "unrelated.test"} {
				uri := "http://" + host + "/"
				text := "ordinary independent fixture"
				if host != "good.test" {
					text = "juniorfixture intimatefixture catalogfixture"
				}
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(fmt.Sprint(i))}, EffectiveURI: uri, HTTPCode: 200, Success: true, Timestamp: int64(i + 1)}, Features: map[string]interface{}{"text": text, "title": "Synthetic fixture"}}
				var links []report.URL
				if host == "root.test" {
					links = []report.URL{{URI: "http://related.test/", Origin: uri}, {URI: "http://good.test/", Origin: uri}}
				}
				require.NoError(t, ledger.RecordDiscovery(context.Background(), fmt.Sprint(i), c, links))
				m, e := types.NewMessage(c, types.CompositeAnalysisType)
				require.NoError(t, e)
				raw, e := json.Marshal(m)
				require.NoError(t, e)
				require.NoError(t, sink.Append(append(raw, '\n')))
			}
			require.NoError(t, ledger.Close())
			if compressed {
				require.NoError(t, sink.Convert(context.Background(), history.Options{}, nil))
			}
			require.NoError(t, sink.Close())
			workspaceCall(t, w, "protection_reassess", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "protect-review", "host": "root.test", "review_depth": 1, "candidate_limit": 100})
			op := waitMaintenance(t, w, cid, "protect-review")
			progress := op["maintenance"].(map[string]interface{})
			require.True(t, progress["complete"].(bool))
			require.EqualValues(t, 2, progress["blocked"])
			require.ErrorIs(t, w.protection.Check("http://root.test/"), protection.ErrBlocked)
			require.ErrorIs(t, w.protection.Check("http://related.test/"), protection.ErrBlocked)
			require.NoError(t, w.protection.Check("http://good.test/"))
			require.NoError(t, w.protection.Check("http://unrelated.test/"))
			reader, e := history.Open(path)
			require.NoError(t, e)
			raw, e := io.ReadAll(reader)
			require.NoError(t, e)
			reader.Close()
			require.NotContains(t, string(raw), "root.test")
			require.NotContains(t, string(raw), "http://related.test/")
			require.Contains(t, string(raw), "good.test")
			require.Contains(t, string(raw), "unrelated.test")
		})
	}
}
func TestHistoryConversionAndStreamingSnapshotOperations(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	path, e := resultPath(w.records[cid].Runs[0], w.runRoot(cid, rid))
	require.NoError(t, e)
	raw := []byte("{\"fixture\":18446744073709551615}\n")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	workspaceCall(t, w, "history_convert", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "convert"})
	waitMaintenance(t, w, cid, "convert")
	require.True(t, history.Segmented(path))
	r, e := history.Open(path)
	require.NoError(t, e)
	converted, e := io.ReadAll(r)
	require.NoError(t, e)
	r.Close()
	require.Equal(t, raw, converted)
	var out bytes.Buffer
	require.NoError(t, w.StreamStorageAudit(context.Background(), cid, rid, "audit", 1, &out))
	z, e := gzip.NewReader(bytes.NewReader(out.Bytes()))
	require.NoError(t, e)
	data, e := io.ReadAll(z)
	require.NoError(t, e)
	z.Close()
	var summary frontier.AuditSummary
	lines := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
	require.NoError(t, json.Unmarshal(lines[len(lines)-1], &summary))
	require.True(t, summary.Complete)
	require.EqualValues(t, 3, summary.StagedRecords)
	require.NotContains(t, string(data), "queued.test")
	waitMaintenance(t, w, cid, "audit")
	require.FileExists(t, filepath.Join(w.runRoot(cid, rid), "frontier", "MANIFEST"))
}

func TestStorageAuditClosedStreamNeverWritesAfterCancellation(t *testing.T) {
	var raw bytes.Buffer
	z, e := gzip.NewWriterLevel(&raw, gzip.BestSpeed)
	require.NoError(t, e)
	stream := &auditStreamWriter{z: z}
	_, e = stream.Write([]byte("metadata"))
	require.NoError(t, e)
	require.NoError(t, stream.finish(false))
	size := raw.Len()
	_, e = stream.Write([]byte("late"))
	require.ErrorIs(t, e, context.Canceled)
	require.Equal(t, size, raw.Len())
	reader, e := gzip.NewReader(bytes.NewReader(raw.Bytes()))
	if e == nil {
		_, e = io.ReadAll(reader)
		reader.Close()
	}
	require.Error(t, e)
}

func TestQueuedAuditCancellationDetachesHTTPConsumer(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	slot := w.slots[cid]
	slot.mu.Lock()
	locked := true
	defer func() {
		if locked {
			slot.mu.Unlock()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.StreamStorageAudit(ctx, cid, rid, "cancel-audit", 1, io.Discard) }()
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, op := range w.records[cid].Operations {
			if op.ID == "cancel-audit" {
				return true
			}
		}
		return false
	}, time.Second, 5*time.Millisecond)
	cancel()
	select {
	case e := <-done:
		require.ErrorIs(t, e, context.Canceled)
	case <-time.After(2 * time.Second):
		slot.mu.Unlock()
		locked = false
		t.Fatal("cancelled queued export retained its consumer")
	}
	slot.mu.Unlock()
	locked = false
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, op := range w.records[cid].Operations {
			if op.ID == "cancel-audit" {
				if op.State == "cancelled" {
					require.Empty(t, op.Error)
					return op.CancelRequested
				}
				return false
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond)
	options := w.options
	require.NoError(t, w.Close())
	restored, err := NewWorkspace(context.Background(), options)
	require.NoError(t, err, "a cancellation written by the operation runner must survive restart")
	defer restored.Close()
	require.Equal(t, rid, restored.records[cid].Runs[0].ID)
	found := false
	for _, op := range restored.records[cid].Operations {
		if op.ID == "cancel-audit" {
			found = true
			require.Equal(t, "cancelled", op.State)
			require.True(t, op.CancelRequested)
		}
	}
	require.True(t, found)
}

func TestReassessmentAndConversionCoverEveryJSONLSink(t *testing.T) {
	for _, seedFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(seedFirst), func(t *testing.T) {
			w, cid, rid := maintenanceFixture(t)
			run := w.records[cid].Runs[0]
			root := w.runRoot(cid, rid)
			app, e := CompileCrawl(root, rid, run.Definition)
			require.NoError(t, e)
			path1, e := resultPath(run, root)
			require.NoError(t, e)
			path2 := filepath.Join(root, "second-results.jsonl")
			for _, definition := range app.Workers {
				if definition.Type == "jsonl_sink" {
					definition.Name = "second-save"
					definition.Parameters = json.RawMessage(fmt.Sprintf(`{"path":%q}`, path2))
					app.Workers = append(app.Workers, definition)
					break
				}
			}
			w.mu.Lock()
			w.records[cid].Runs[0].Expert = &app
			require.NoError(t, w.saveLocked())
			w.mu.Unlock()
			run = w.records[cid].Runs[0]
			rule := protection.Rule{ID: "harmless-multi-source", Enabled: true, Mode: "context", Version: 2, Groups: [][]string{{"juniorfixture"}, {"intimatefixture"}, {"catalogfixture"}}, WindowTokens: 32}
			require.NoError(t, w.protection.Update(w.protection.Configuration().Revision, nil, []protection.Rule{rule}))
			ledger, e := report.Open(savedRunReportPath(root, run), false)
			require.NoError(t, e)
			for n, path := range []string{path1, path2} {
				uri, text := "http://independent.test/", "ordinary harmless fixture"
				if n == 1 {
					uri = "http://second-only.test/"
					text = "juniorfixture intimatefixture catalogfixture"
				}
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(fmt.Sprint(n))}, EffectiveURI: uri, HTTPCode: 200, Success: true}, Features: map[string]interface{}{"text": text, "title": "Fixture"}}
				m, e := types.NewMessage(c, types.CompositeAnalysisType)
				require.NoError(t, e)
				raw, e := json.Marshal(m)
				require.NoError(t, e)
				require.NoError(t, os.WriteFile(path, append(raw, '\n'), 0600))
				require.NoError(t, ledger.RecordDiscovery(context.Background(), fmt.Sprint(n), c, nil))
			}
			require.NoError(t, ledger.Close())
			workspaceCall(t, w, "history_convert", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "multi-convert"})
			converted := waitMaintenance(t, w, cid, "multi-convert")
			require.EqualValues(t, 2, converted["maintenance"].(map[string]interface{})["sources"])
			require.True(t, history.Segmented(path1))
			require.True(t, history.Segmented(path2))
			req := map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "multi-review"}
			if seedFirst {
				req["host"] = "second-only.test"
			}
			workspaceCall(t, w, "protection_reassess", req)
			op := waitMaintenance(t, w, cid, "multi-review")
			require.EqualValues(t, 2, op["maintenance"].(map[string]interface{})["sources"])
			require.ErrorIs(t, w.protection.Check("http://second-only.test/"), protection.ErrBlocked)
			require.NoError(t, w.protection.Check("http://independent.test/"))
			r, e := history.Open(path1)
			require.NoError(t, e)
			raw, e := io.ReadAll(r)
			require.NoError(t, e)
			r.Close()
			require.Contains(t, string(raw), "independent.test")
			require.NoError(t, protection.VerifyJSONL(context.Background(), path2, func(raw string) bool { return bytes.Contains([]byte(raw), []byte("second-only.test")) }))
		})
	}
}

func TestPurgeWaitsForHistoricalReadersToReleaseCopies(t *testing.T) {
	w, cid, _ := maintenanceFixture(t)
	w.mu.Lock()
	if w.reportImports == nil {
		w.reportImports = map[string]bool{}
	}
	w.reportImports["synthetic-reader"] = true
	w.mu.Unlock()
	_, e := w.protection.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	require.False(t, w.reportImportActive(cid))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.waitReportReaders(ctx) }()
	select {
	case <-done:
		t.Fatal("reader fence returned before copy was released")
	case <-time.After(20 * time.Millisecond):
	}
	w.mu.Lock()
	delete(w.reportImports, "synthetic-reader")
	w.mu.Unlock()
	require.NoError(t, <-done)
}

func TestProtectionCancelsSnapshotsButRetainsReassessment(t *testing.T) {
	w, cid, _ := maintenanceFixture(t)
	for _, action := range []string{"storage_audit", "history_convert", "repeated_analyze", "protection_reassess"} {
		ctx, cancel := context.WithCancel(context.Background())
		w.mu.Lock()
		w.repeatedJobs = map[string]context.CancelFunc{cid: cancel}
		w.records[cid].Operations = map[string]*Operation{"test-background": {ID: "test-background", Action: action, State: "running"}}
		w.mu.Unlock()
		w.cancelProtectionAnalyses()
		if action == "protection_reassess" {
			require.NoError(t, ctx.Err())
		} else {
			require.ErrorIs(t, ctx.Err(), context.Canceled)
		}
		cancel()
	}
}

func TestProtectionReassessmentRetainsURLCoverageWithoutSavedText(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	rule := protection.Rule{ID: "synthetic-url", Enabled: true, Phrases: []string{"fixture-url-indicator"}}
	require.NoError(t, w.protection.Update(w.protection.Configuration().Revision, nil, []protection.Rule{rule}))
	path, e := resultPath(w.records[cid].Runs[0], w.runRoot(cid, rid))
	require.NoError(t, e)
	sink, e := history.NewWriter(path, history.Options{})
	require.NoError(t, e)
	for _, host := range []string{"only-url.test", "legacy-url.test"} {
		uri := "http://" + host + "/fixture-url-indicator"
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(host)}, HTTPCode: 200, Success: true}}
		if host == "only-url.test" {
			c.EffectiveURI = uri
		}
		m, e := types.NewMessage(c, types.CompositeAnalysisType)
		require.NoError(t, e)
		raw, e := json.Marshal(m)
		require.NoError(t, e)
		require.NoError(t, sink.Append(append(raw, '\n')))
	}
	require.NoError(t, sink.Close())
	workspaceCall(t, w, "protection_reassess", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "url-only", "candidate_limit": 100})
	op := waitMaintenance(t, w, cid, "url-only")
	require.EqualValues(t, 2, op["maintenance"].(map[string]interface{})["blocked"])
	require.ErrorIs(t, w.protection.Check("http://only-url.test/"), protection.ErrBlocked)
	require.ErrorIs(t, w.protection.Check("http://legacy-url.test/"), protection.ErrBlocked)
}
