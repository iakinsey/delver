package application

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func recordsWorkspace(t *testing.T) (*Workspace, *CrawlRecord) {
	t.Helper()
	w, err := NewWorkspace(context.Background(), Options{DataDirectory: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	d := DefaultCrawlDefinition()
	d.Name = "Records fixture"
	d.Seeds = []string{"http://fixture.test/"}
	record := createWorkspaceCrawl(t, w, d)
	id := record["id"].(string)
	w.mu.Lock()
	r := w.records[id]
	for i := 0; i < 2; i++ {
		r.Runs = append(r.Runs, CrawlRun{ID: string(types.NewV4()), Created: time.Now().Unix() + int64(i), State: "completed", Definition: d})
	}
	w.mu.Unlock()
	for n, run := range r.Runs {
		a, err := prepareRunPipeline(w.runRoot(id, run.ID), run)
		require.NoError(t, err)
		s, err := report.Open(a.Config.API.OperationsPath+".report.sqlite", false)
		require.NoError(t, err)
		for i := 0; i < 55; i++ {
			c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: fmt.Sprintf("http://fixture.test/%d", i), RequestID: types.UUID(fmt.Sprintf("%d-%d", n, i))}, Timestamp: 100 + int64(i), HTTPCode: 200, Success: true}, Features: map[string]interface{}{"title": fmt.Sprintf("Fixture %d", i)}}
			require.NoError(t, s.RecordDiscovery(context.Background(), "", c, []report.URL{{URI: c.URI}}))
		}
		require.NoError(t, s.Close())
	}
	return w, r
}
func TestWorkspaceSavedRecordsPaginationAndRunScoping(t *testing.T) {
	w, r := recordsWorkspace(t)
	request := map[string]interface{}{"crawl_id": r.ID, "all_runs": true, "limit": 50}
	first := workspaceCall(t, w, "records", request).(map[string]interface{})
	rows := decodeSavedRecords(first["rows"])
	require.Len(t, rows, 50)
	require.NotEmpty(t, first["next"])
	seen := map[string]bool{}
	for _, row := range rows {
		seen[row.RunID+row.Key] = true
	}
	for first["next"] != "" {
		request["after"] = first["next"]
		first = workspaceCall(t, w, "records", request).(map[string]interface{})
		for _, row := range decodeSavedRecords(first["rows"]) {
			require.False(t, seen[row.RunID+row.Key])
			seen[row.RunID+row.Key] = true
		}
	}
	require.Len(t, seen, 110)
	latest := workspaceCall(t, w, "records", map[string]interface{}{"crawl_id": r.ID}).(map[string]interface{})
	for _, row := range decodeSavedRecords(latest["rows"]) {
		require.Equal(t, r.Runs[1].ID, row.RunID)
	}
	historical := workspaceCall(t, w, "records", map[string]interface{}{"crawl_id": r.ID, "run_id": r.Runs[0].ID}).(map[string]interface{})
	for _, row := range decodeSavedRecords(historical["rows"]) {
		require.Equal(t, r.Runs[0].ID, row.RunID)
	}
	raw, _ := json.Marshal(map[string]interface{}{"crawl_id": r.ID, "after": "not-a-cursor"})
	_, err := w.HandleCrawls(context.Background(), "records", raw)
	require.Error(t, err)
	hostValue := workspaceCall(t, w, "host_report", map[string]interface{}{"crawl_id": r.ID, "host": "fixture.test"})
	hostBytes, _ := json.Marshal(hostValue)
	var host report.HostReport
	require.NoError(t, json.Unmarshal(hostBytes, &host))
	require.EqualValues(t, 55, host.Attempts)
}
func TestWorkspaceSavedRecordBackfillReplayAndPartialAppend(t *testing.T) {
	w, r := recordsWorkspace(t)
	run := r.Runs[0]
	path, err := resultPath(run, w.runRoot(r.ID, run.ID))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://history.test/page", RequestID: "history"}, Timestamp: 300, HTTPCode: 200, Success: true}, Features: map[string]interface{}{"title": "Historical"}}
	envelope, err := types.NewMessage(c, types.CompositeAnalysisType)
	require.NoError(t, err)
	line, err := json.Marshal(envelope)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(append([]byte{}, line...), '\n'), 0600))
	a, err := prepareRunPipeline(w.runRoot(r.ID, run.ID), run)
	require.NoError(t, err)
	s, err := report.Open(a.Config.API.OperationsPath+".report.sqlite", false)
	require.NoError(t, err)
	defer s.Close()
	w.background.Add(1)
	w.backfillReport(r.ID, run.ID, a.Config.API.OperationsPath+".report.sqlite", a.Config.API.OperationsPath, w.slots[r.ID])
	rows, err := s.Records(context.Background(), report.RecordQuery{Host: "history.test"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	c.RequestID = "appended"
	c.Timestamp = 301
	envelope, err = types.NewMessage(c, types.CompositeAnalysisType)
	require.NoError(t, err)
	line, err = json.Marshal(envelope)
	require.NoError(t, err)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.Write(line[:len(line)/2])
	require.NoError(t, err)
	file.Close()
	w.background.Add(1)
	w.backfillReport(r.ID, run.ID, a.Config.API.OperationsPath+".report.sqlite", a.Config.API.OperationsPath, w.slots[r.ID])
	rows, err = s.Records(context.Background(), report.RecordQuery{Host: "history.test"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	file, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.Write(append(line[len(line)/2:], '\n'))
	require.NoError(t, err)
	file.Close()
	w.background.Add(1)
	w.backfillReport(r.ID, run.ID, a.Config.API.OperationsPath+".report.sqlite", a.Config.API.OperationsPath, w.slots[r.ID])
	rows, err = s.Records(context.Background(), report.RecordQuery{Host: "history.test"})
	require.NoError(t, err)
	require.Len(t, rows, 2)

	file, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.Write(append(bytes.Repeat([]byte("x"), 9<<20), '\n'))
	require.NoError(t, err)
	_, err = file.WriteString("{broken}\n")
	require.NoError(t, err)
	file.Close()
	w.background.Add(1)
	w.backfillReport(r.ID, run.ID, a.Config.API.OperationsPath+".report.sqlite", a.Config.API.OperationsPath, w.slots[r.ID])
	coverageJSON, err := s.Progress(context.Background(), "records_coverage")
	require.NoError(t, err)
	var coverage map[string]int64
	require.NoError(t, json.Unmarshal([]byte(coverageJSON), &coverage))
	require.EqualValues(t, 1, coverage["oversized"])
	require.EqualValues(t, 1, coverage["malformed"])

	// Fail exactly at the replacement cursor update. The source identity must
	// roll back with it, or restart would seek into the middle of the new file.
	key := ""
	for _, worker := range a.Workers {
		if worker.Type == "jsonl_sink" {
			key = "records-v1:jsonl:" + worker.Name
			break
		}
	}
	require.NotEmpty(t, key)
	oldIdentity, err := s.Progress(context.Background(), key+":identity")
	require.NoError(t, err)
	c.URI = "http://replacement.test/page"
	c.RequestID = "replacement"
	c.Timestamp = 400
	envelope, err = types.NewMessage(c, types.CompositeAnalysisType)
	require.NoError(t, err)
	line, err = json.Marshal(envelope)
	require.NoError(t, err)
	replacement := append(append([]byte{}, line...), '\n')
	replacement = append(replacement, bytes.Repeat([]byte("x"), 10<<20)...)
	replacement = append(replacement, '\n')
	require.NoError(t, os.WriteFile(path+".replacement", replacement, 0600))
	require.NoError(t, os.Rename(path+".replacement", path))
	db, err := sql.Open("sqlite3", a.Config.API.OperationsPath+".report.sqlite")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TRIGGER replacement_cursor_fault BEFORE UPDATE ON progress WHEN NEW.key='" + strings.ReplaceAll(key, "'", "''") + "' BEGIN SELECT RAISE(ABORT, 'checkpoint fault'); END")
	require.NoError(t, err)
	w.background.Add(1)
	w.backfillReport(r.ID, run.ID, a.Config.API.OperationsPath+".report.sqlite", a.Config.API.OperationsPath, w.slots[r.ID])
	identityAfterFault, err := s.Progress(context.Background(), key+":identity")
	require.NoError(t, err)
	require.Equal(t, oldIdentity, identityAfterFault)
	rows, err = s.Records(context.Background(), report.RecordQuery{Host: "replacement.test"})
	require.NoError(t, err)
	require.Empty(t, rows)
	state, err := s.Progress(context.Background(), "records_state")
	require.NoError(t, err)
	require.Equal(t, "error", state)
	_, err = db.Exec("DROP TRIGGER replacement_cursor_fault")
	require.NoError(t, err)
	w.background.Add(1)
	w.backfillReport(r.ID, run.ID, a.Config.API.OperationsPath+".report.sqlite", a.Config.API.OperationsPath, w.slots[r.ID])
	rows, err = s.Records(context.Background(), report.RecordQuery{Host: "replacement.test"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	newIdentity, err := s.Progress(context.Background(), key+":identity")
	require.NoError(t, err)
	require.NotEqual(t, oldIdentity, newIdentity)
}

func decodeSavedRecords(value interface{}) []report.SavedRecord {
	b, _ := json.Marshal(value)
	var records []report.SavedRecord
	json.Unmarshal(b, &records)
	return records
}

func TestWorkspaceRecordsAvailableWhileProtectionCleanupPending(t *testing.T) {
	w, r := recordsWorkspace(t)
	release, err := w.holdProtectionCleanup(context.Background())
	require.NoError(t, err)
	defer release()
	_, err = w.protection.Trigger("http://unrelated.test/", "synthetic", r.ID, r.Runs[0].ID, 0)
	require.Error(t, err)
	require.True(t, w.protection.HasUnfinished())
	page := workspaceCall(t, w, "records", map[string]interface{}{"crawl_id": r.ID, "limit": 50}).(map[string]interface{})
	require.Len(t, decodeSavedRecords(page["rows"]), 50)
}
