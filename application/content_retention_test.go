package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/extractors"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"
	"github.com/stretchr/testify/require"
)

func TestRetentionPreparationIsCompleteAndNonDestructive(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "compressed"}[compressed], func(t *testing.T) {
			w, cid, rid := maintenanceFixture(t)
			run := w.records[cid].Runs[0]
			path, e := resultPath(run, w.runRoot(cid, rid))
			require.NoError(t, e)
			writer, e := history.NewWriter(path, history.Options{})
			require.NoError(t, e)
			for i := 0; i < 3; i++ {
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/", RequestID: types.UUID(string(rune('a' + i)))}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{"text": "ordinary synthetic page content", "ngram": map[int][][]string{1: {{"ordinary"}}, 3: {{"ordinary", "synthetic", "page"}}}, "title": "Retained title"}}
				m, e := types.NewMessage(c, types.CompositeAnalysisType)
				require.NoError(t, e)
				raw, e := json.Marshal(m)
				require.NoError(t, e)
				require.NoError(t, writer.Append(append(raw, '\n')))
			}
			if compressed {
				require.NoError(t, writer.Convert(context.Background(), history.Options{}, nil))
			}
			require.NoError(t, writer.Close())
			original, e := history.Open(path)
			require.NoError(t, e)
			before, e := os.ReadFile(path)
			require.NoError(t, e)
			original.Close()
			workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "prepare"})
			op := waitMaintenance(t, w, cid, "prepare")
			progress := op["maintenance"].(map[string]interface{})
			require.Equal(t, "local_sources_verified", progress["phase"])
			require.EqualValues(t, 3, progress["evaluable"])
			require.EqualValues(t, 3, progress["ngram_outputs"])
			require.True(t, progress["record_parity_complete"].(bool))
			require.False(t, progress["shadow_complete"].(bool))
			require.Zero(t, progress["shadow_records"])
			require.NotContains(t, progress, "baseline_analysis_sha256")
			after, e := os.ReadFile(path)
			require.NoError(t, e)
			require.Equal(t, before, after, "preparation must not remove content")
			ledger, e := report.Open(savedRunReportPath(w.runRoot(cid, rid), run), false)
			require.NoError(t, e)
			defer ledger.Close()
			proof, e := ledger.ContentRetentionReceipt(context.Background(), "prepare", path, 0)
			require.NoError(t, e)
			require.True(t, proof.BodyAvailable)
			require.NotEmpty(t, proof.InputSHA256)
			require.NotContains(t, string(mustContentJSON(t, proof)), "ordinary synthetic page content")
		})
	}
}

// Full detector-state replay belongs to the controlled regression corpus, not
// to each production text-removal preparation.
func TestTextEvidenceDetectorStateParity(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	run := w.records[cid].Runs[0]
	path, err := resultPath(run, w.runRoot(cid, rid))
	require.NoError(t, err)
	writer, err := history.NewWriter(path, history.Options{})
	require.NoError(t, err)
	signature := make(trap.HashVector, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	for i := 0; i < 18; i++ {
		host := fmt.Sprintf("replica-%d.test", i%3)
		body := "ordinary synthetic repeated content with meaningful independent words for parity verification"
		if i >= 12 {
			host = fmt.Sprintf("independent-%d.test", i)
			body = fmt.Sprintf("botany horticulture garden plant species %d research cultivation photographs observations", i)
		}
		uri := "http://" + host + "/"
		links := []string{"http://peer-one.test/", "http://peer-two.test/"}
		observation := trap.Observation{URI: uri, Site: host, Signature: signature, Tokens: 80, Destinations: links, Links: len(links)}
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(fmt.Sprintf("evidence-%d", i)), QueuedAt: int64(i + 1)}, EffectiveURI: uri, Success: true, HTTPCode: 200, Timestamp: int64(i + 1)}, Features: map[string]interface{}{features.TextField: body, features.UrlField: links, features.AdversarialField: features.Adversarial{Structure: &observation}}}
		m, err := types.NewMessage(c, types.CompositeAnalysisType)
		require.NoError(t, err)
		require.NoError(t, writer.Append(append(mustContentJSON(t, m), '\n')))
	}
	require.NoError(t, writer.Close())
	workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "prepare-state-corpus"})
	waitMaintenance(t, w, cid, "prepare-state-corpus")
	ledger, err := report.Open(savedRunReportPath(w.runRoot(cid, rid), run), false)
	require.NoError(t, err)
	defer ledger.Close()
	raw, err := ledger.LoadContentRetention(context.Background(), "prepare-state-corpus")
	require.NoError(t, err)
	var prepared textPreparation
	require.NoError(t, json.Unmarshal(raw, &prepared))
	app, err := prepareRunPipeline(w.runRoot(cid, rid), run)
	require.NoError(t, err)
	require.NoError(t, w.verifyTextShadow(context.Background(), w.records[cid], w.slots[cid], run, app, []string{path}, ledger, &prepared, &Operation{ID: "controlled-state-replay"}))
	require.True(t, prepared.ShadowComplete)
	require.EqualValues(t, 18, prepared.ShadowRecords)
	require.Equal(t, prepared.BaselineAnalysisSHA256, prepared.EvidenceAnalysisSHA256)
	require.NotEqual(t, fmt.Sprintf("%x", sha256.Sum256(nil)), prepared.BaselineAnalysisSHA256, "the corpus must produce nonempty detector state")
}

func TestRecordParityPreparationResumesReceiptsAfterCancellation(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	run := w.records[cid].Runs[0]
	path, err := resultPath(run, w.runRoot(cid, rid))
	require.NoError(t, err)
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{"text": "ordinary synthetic historical body", "ngram": []string{"synthetic body"}}}
	m, err := types.NewMessage(c, types.CompositeAnalysisType)
	require.NoError(t, err)
	original := append(mustContentJSON(t, m), '\n')
	require.NoError(t, os.WriteFile(path, original, 0600))
	slot := w.slots[cid]
	// Let the saved-record comparisons finish, then hold queue access until the
	// real cancellation command is accepted. No timing-dependent large fixture.
	slot.mu.Lock()
	locked := true
	defer func() {
		if locked {
			slot.mu.Unlock()
		}
	}()
	workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "interrupted-record-preparation"})
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, op := range w.records[cid].Operations {
			if op.ID == "interrupted-record-preparation" && op.Maintenance != nil {
				return op.Maintenance.SourceIndex == 1
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
	workspaceCall(t, w, "maintenance_cancel", map[string]interface{}{"crawl_id": cid, "revision": 1, "operation_id": "interrupted-record-preparation"})
	slot.mu.Unlock()
	locked = false
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, op := range w.records[cid].Operations {
			if op.ID == "interrupted-record-preparation" && op.State != "running" && op.State != "accepted" {
				require.Equal(t, "cancelled", op.State)
				require.Empty(t, op.Error)
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
	ledger, err := report.Open(savedRunReportPath(w.runRoot(cid, rid), run), false)
	require.NoError(t, err)
	defer ledger.Close()
	count, err := ledger.ContentReceiptCount(context.Background(), "interrupted-record-preparation", path)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "resume-record-preparation", "resume": "interrupted-record-preparation"})
	completed := waitMaintenance(t, w, cid, "resume-record-preparation")["maintenance"].(map[string]interface{})
	require.True(t, completed["record_parity_complete"].(bool))
	require.False(t, completed["shadow_complete"].(bool))
	require.EqualValues(t, 1, completed["records"])
	require.Equal(t, "interrupted-record-preparation", completed["job_id"])
	count, err = ledger.ContentReceiptCount(context.Background(), "interrupted-record-preparation", path)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
}

func TestRemovalRejectsIncompleteCertificatesAndAcceptsLegacyParity(t *testing.T) {
	for _, name := range []string{"legacy", "missing", "empty legacy", "contradictory", "unread source"} {
		t.Run(name, func(t *testing.T) {
			w, cid, rid := maintenanceFixture(t)
			run := w.records[cid].Runs[0]
			path, err := resultPath(run, w.runRoot(cid, rid))
			require.NoError(t, err)
			m, err := types.NewMessage(message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}}, Features: map[string]interface{}{"text": "ordinary synthetic retained content", "title": "Metadata"}}, types.CompositeAnalysisType)
			require.NoError(t, err)
			original := append(mustContentJSON(t, m), '\n')
			require.NoError(t, os.WriteFile(path, original, 0600))
			workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "certificate"})
			waitMaintenance(t, w, cid, "certificate")
			ledger, err := report.Open(savedRunReportPath(w.runRoot(cid, rid), run), false)
			require.NoError(t, err)
			defer ledger.Close()
			raw, err := ledger.LoadContentRetention(context.Background(), "certificate")
			require.NoError(t, err)
			var p textPreparation
			require.NoError(t, json.Unmarshal(raw, &p))
			p.RecordParityComplete = false
			switch name {
			case "legacy":
				p.ShadowComplete = true
				p.BaselineAnalysisSHA256 = fmt.Sprintf("%064x", 1)
				p.EvidenceAnalysisSHA256 = p.BaselineAnalysisSHA256
			case "empty legacy":
				p.ShadowComplete = true
			case "contradictory":
				p.RecordParityComplete, p.ShadowComplete = true, true
				p.BaselineAnalysisSHA256, p.EvidenceAnalysisSHA256 = fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2)
			case "unread source":
				p.RecordParityComplete, p.ReadComplete = true, false
			}
			require.NoError(t, ledger.CommitContentRetention(context.Background(), "certificate", p, nil))
			workspaceCall(t, w, "text_remove", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "remove-certificate", "preparation": "certificate", "confirm": true, "inventory_complete": true})
			if name == "legacy" {
				waitMaintenance(t, w, cid, "remove-certificate")
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NotContains(t, string(after), "ordinary synthetic retained content")
				require.Contains(t, string(after), "Metadata")
			} else {
				require.Eventually(t, func() bool {
					w.mu.Lock()
					defer w.mu.Unlock()
					for _, op := range w.records[cid].Operations {
						if op.ID == "remove-certificate" && op.State != "running" && op.State != "accepted" {
							require.Equal(t, "failed", op.State)
							require.Contains(t, op.Error, "parity gate")
							return true
						}
					}
					return false
				}, 5*time.Second, time.Millisecond)
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, original, after)
			}
		})
	}
}
func TestGuidedRetentionDefaultAndBothDirections(t *testing.T) {
	d := DefaultCrawlDefinition()
	require.False(t, d.RetainTextContent)
	d.Seeds = []string{"http://fixture.test/"}
	for _, retain := range []bool{false, true, false} {
		d.RetainTextContent = retain
		app, e := CompileCrawl(t.TempDir(), "same-run", d)
		require.NoError(t, e)
		require.Equal(t, retain, app.Config.RetainTextContent)
		encoded, e := json.Marshal(app)
		require.NoError(t, e)
		var restored map[string]interface{}
		require.NoError(t, json.Unmarshal(encoded, &restored))
		require.Equal(t, retain, restored["config"].(map[string]interface{})["retain_text_content"])
	}
}
func mustContentJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	raw, e := json.Marshal(v)
	require.NoError(t, e)
	return raw
}

func TestRetentionWorkspaceFormatFenceAndExactMigrationBackup(t *testing.T) {
	root := t.TempDir()
	w, e := NewWorkspace(context.Background(), Options{DataDirectory: root})
	require.NoError(t, e)
	path := w.root + "/crawls.json"
	w.mu.Lock()
	require.NoError(t, w.saveLocked())
	w.mu.Unlock()
	require.NoError(t, w.Close())
	current, e := os.ReadFile(path)
	require.NoError(t, e)
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(current, &doc))
	require.JSONEq(t, "3", string(doc["schema_version"]))
	doc["schema_version"] = json.RawMessage("2")
	legacy, e := json.Marshal(doc)
	require.NoError(t, e)
	require.NoError(t, os.WriteFile(path, legacy, 0600))
	w, e = NewWorkspace(context.Background(), Options{DataDirectory: root})
	require.NoError(t, e)
	require.NoError(t, w.Close())
	backup, e := os.ReadFile(w.root + "/migration-backups/crawls-v2.json")
	require.NoError(t, e)
	require.Equal(t, legacy, backup)
	rewritten, e := os.ReadFile(path)
	require.NoError(t, e)
	require.NoError(t, json.Unmarshal(rewritten, &doc))
	require.JSONEq(t, "3", string(doc["schema_version"]))
	doc["schema_version"] = json.RawMessage("999")
	future, e := json.Marshal(doc)
	require.NoError(t, e)
	require.NoError(t, os.WriteFile(path, future, 0600))
	_, e = NewWorkspace(context.Background(), Options{DataDirectory: root})
	require.Error(t, e)
	require.Contains(t, e.Error(), "unsupported workspace schema")
}

type contentFixtureWorker struct{}

func (contentFixtureWorker) OnMessage(types.Message) (interface{}, error) { return nil, nil }
func (contentFixtureWorker) OnComplete()                                  {}
func TestNoTextRejectsUndeclaredCustomPersistence(t *testing.T) {
	RegisterWorker("retention-custom-fixture", func(json.RawMessage, map[string]interface{}) (worker.Worker, error) {
		return contentFixtureWorker{}, nil
	})
	defer RegisterWorker("retention-custom-fixture", nil)
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"http://fixture.test/"}
	app, e := CompileCrawl(t.TempDir(), "fixture", d)
	require.NoError(t, e)
	app.Workers = append(app.Workers, config.Worker{Name: "custom", Type: "retention-custom-fixture", Inbox: "analyzed", Parameters: json.RawMessage(`{}`)})
	_, e = prepareApplication(app)
	require.Error(t, e)
	require.Contains(t, e.Error(), "content_metadata_only")
	app.Config.RetainTextContent = true
	_, e = prepareApplication(app)
	require.NoError(t, e)
	app.Config.RetainTextContent = false
	RegisterWorker("retention-custom-fixture", func(json.RawMessage, map[string]interface{}) (worker.Worker, error) {
		return contentFixtureWorker{}, nil
	}, ContentMetadataOnly)
	_, e = prepareApplication(app)
	require.NoError(t, e)
}

func TestTextRemovalRequiresGateAndRemovesBothOutputs(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	run := w.records[cid].Runs[0]
	path, e := resultPath(run, w.runRoot(cid, rid))
	require.NoError(t, e)
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}}, Features: map[string]interface{}{"text": "synthetic body retained until verified", "ngram": map[int][][]string{1: {{"synthetic"}}, 2: {{"synthetic", "body"}}}, "title": "Metadata"}}
	envelope, e := types.NewMessage(c, types.CompositeAnalysisType)
	require.NoError(t, e)
	raw := append(mustContentJSON(t, envelope), '\n')
	require.NoError(t, os.WriteFile(path, raw, 0600))
	// A non-destructive failed operation must not manufacture its own baseline.
	workspaceCall(t, w, "text_remove", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "missing-gate", "preparation": "absent", "confirm": true, "inventory_complete": true})
	require.Eventually(t, func() bool {
		ops := workspaceCall(t, w, "operations", map[string]interface{}{"crawl_id": cid}).(map[string]interface{})
		for _, v := range ops {
			op := v.(map[string]interface{})
			if op["id"] == "missing-gate" {
				return op["state"] == "failed"
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond)
	untouched, e := os.ReadFile(path)
	require.NoError(t, e)
	require.Equal(t, raw, untouched)
	workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "prepare-removal"})
	waitMaintenance(t, w, cid, "prepare-removal")
	workspaceCall(t, w, "text_remove", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "remove", "preparation": "prepare-removal", "confirm": true, "inventory_complete": true})
	waitMaintenance(t, w, cid, "remove")
	reader, e := history.Open(path)
	require.NoError(t, e)
	clean, e := io.ReadAll(reader)
	require.NoError(t, e)
	reader.Close()
	require.NotContains(t, string(clean), "synthetic body retained until verified")
	require.NotContains(t, string(clean), `"ngram"`)
	require.Contains(t, string(clean), "Metadata")
	require.Equal(t, rid, w.records[cid].Runs[0].ID)
	require.Equal(t, "stopped", w.records[cid].Runs[0].State)
}

func TestNoTextRejectsNilBodyExtractor(t *testing.T) {
	const name = "retention-nil-body-fixture"
	extractors.Register(name, nil, func() extractors.Extractor { return nil }, extractors.ContentBodyOutput)
	app := config.Application{Workers: []config.Worker{{Type: "composite_extractor", Parameters: json.RawMessage(`{"enabled":["retention-nil-body-fixture"]}`)}}}
	_, err := prepareContentPolicy(app)
	require.Error(t, err)
	require.Contains(t, err.Error(), "body-output extractor name")
}
