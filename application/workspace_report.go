package application

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/errs"
	"github.com/iakinsey/delver/types/message"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Report requests use their own compact endpoints, never the full status/source
// response. Existing run ownership and storage paths remain authoritative.
func (w *Workspace) handleReport(ctx context.Context, r *CrawlRecord, slot *crawlSlot, action string, raw json.RawMessage) (interface{}, error) {
	var req struct {
		RunID     string `json:"run_id"`
		HideTraps bool   `json:"hide_traps"`
		Query     string `json:"query"`
		After     string `json:"after"`
		Limit     int    `json:"limit"`
		report.GraphOptions
	}
	req.GraphOptions.Depth = 2
	if e := json.Unmarshal(raw, &req); e != nil {
		return nil, e
	}
	slot.mu.Lock()
	w.mu.Lock()
	if w.records[r.ID] != r || r.Deletion != nil {
		w.mu.Unlock()
		slot.mu.Unlock()
		return nil, fmt.Errorf("crawl unavailable")
	}
	var run CrawlRun
	found := false
	for _, candidate := range r.Runs {
		if req.RunID == "" || candidate.ID == req.RunID {
			run = candidate
			found = true
		}
	}
	w.mu.Unlock()
	if !found {
		slot.mu.Unlock()
		return nil, fmt.Errorf("run required")
	}
	// Graph storage is fixed by the saved run. Reading a snapshot does not
	// require compiling workers, validating seeds, or copying custom resources.
	path := savedRunReportPath(w.runRoot(r.ID, run.ID), run)
	var e error
	if strings.HasPrefix(action, "atlas_") {
		if action == "atlas_generate" {
			var excluded []string
			if req.HideTraps {
				slot.mu.Unlock()
				excluded, e = w.reportTrapSites(ctx, r, slot, run.ID)
				if e != nil {
					return nil, e
				}
				slot.mu.Lock()
				w.mu.Lock()
				available := w.records[r.ID] == r && r.Deletion == nil
				w.mu.Unlock()
				if !available {
					slot.mu.Unlock()
					return nil, fmt.Errorf("crawl unavailable")
				}
			}
			defer slot.mu.Unlock()
			return w.handleAtlas(ctx, path, action, raw, req.HideTraps, excluded)
		}
		slot.mu.Unlock()
		return w.handleAtlas(ctx, path, action, raw, req.HideTraps, nil)
	}
	a, e := prepareRunPipeline(w.runRoot(r.ID, run.ID), run)
	if e != nil {
		slot.mu.Unlock()
		return nil, e
	}
	path = a.Config.API.OperationsPath + ".report.sqlite"
	_, statErr := os.Stat(path)
	store, e := report.Open(path, os.IsNotExist(statErr))
	if e != nil {
		slot.mu.Unlock()
		return nil, e
	}

	store.SetProtection(w.protection)
	// Existing legacy data is imported once in a background job. It never holds
	// the crawl slot during a whole scan or invents missing historical links.
	counts, e := store.Counts(ctx)
	recordsDone, _ := store.Progress(ctx, "records_state")
	if e == nil && (counts.Partial || recordsDone != "ready" || action == "records_page" || action == "host_report") {
		done, _ := store.Backfilled(ctx)
		if !done || recordsDone != "ready" || action == "records_page" || action == "host_report" {
			w.mu.Lock()
			if w.reportImports == nil {
				w.reportImports = map[string]bool{}
			}
			if !w.reportImports[path] && !w.closing && !historyConversionActive(r) && !w.protection.HasUnfinished() {
				w.reportImports[path] = true
				w.background.Add(1)
				go w.backfillReport(r.ID, run.ID, path, a.Config.API.OperationsPath, slot)
			}
			w.mu.Unlock()
		}
	}
	supervisor := slot.supervisor
	slot.mu.Unlock()
	defer store.Close()
	if e != nil {
		return nil, e
	}

	if action == "traps" || action == "trap" {
		done, err := store.BackfillTrapFindings(ctx)
		if err != nil {
			return nil, err
		}
		if action == "trap" {
			var input struct {
				ID string `json:"finding_id"`
			}
			if err := json.Unmarshal(raw, &input); err != nil {
				return nil, err
			}
			return store.ReadTrapFinding(ctx, input.ID)
		}
		var input report.TrapQuery
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		page, err := store.ReadTrapFindings(ctx, input)
		page.Indexing = !done
		return page, err
	}

	if action == "records_page" || action == "host_report" {
		var request struct {
			report.RecordQuery
			CursorTime int64  `json:"cursor_time"`
			CursorKey  string `json:"cursor_key"`
			Equal      bool   `json:"cursor_equal"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		indexState, _ := store.Progress(ctx, "records_state")
		if indexState == "" {
			indexState = "indexing"
		}
		indexError, _ := store.Progress(ctx, "records_error")
		indexError = sanitizeText(indexError, a, configurationForSecrets(run.Definition))
		coverageJSON, _ := store.Progress(ctx, "records_coverage")
		var coverage map[string]interface{}
		json.Unmarshal([]byte(coverageJSON), &coverage)
		indexing := map[string]interface{}{"state": indexState, "error": indexError, "coverage": coverage}
		if action == "host_report" {
			if request.Host == "" || len(request.Host) > 1024 {
				return nil, errs.NewRequestError("host required (maximum 1024 characters)")
			}
			if _, err := report.NormalizeHost(request.Host); err != nil {
				return nil, errs.NewRequestError(err.Error())
			}
			result, err := store.HostReport(ctx, request.Host)
			if err != nil {
				return nil, err
			}
			result.Indexing = indexing
			excluded, err := w.reportTrapSites(ctx, r, slot, run.ID)
			if err != nil {
				return nil, err
			}
			for _, siteName := range excluded {
				if site.Key(result.Host) == siteName {
					result.TrapExcluded = true
				}
			}
			for i := range result.Records {
				result.Records[i].Title = sanitizeText(result.Records[i].Title, a, configurationForSecrets(run.Definition))
				result.Records[i].Error = sanitizeText(result.Records[i].Error, a, configurationForSecrets(run.Definition))
			}
			for _, rows := range [][]map[string]interface{}{result.Titles, result.Redirects, result.ContentTypes, result.Languages} {
				for _, row := range rows {
					if value, ok := row["value"].(string); ok {
						row["value"] = sanitizeText(value, a, configurationForSecrets(run.Definition))
					}
				}
			}

			return publicValue(result), nil
		}
		request.AfterTime = request.CursorTime
		request.AfterKey = request.CursorKey
		request.EqualKey = request.Equal
		records, err := store.Records(ctx, request.RecordQuery)
		if err != nil {
			return nil, err
		}
		for i := range records {
			records[i].Title = sanitizeText(records[i].Title, a, configurationForSecrets(run.Definition))
			records[i].Error = sanitizeText(records[i].Error, a, configurationForSecrets(run.Definition))
		}
		return recordPage{Rows: records, Indexing: indexing}, nil
	}
	if action == "hosts" {
		return store.Search(ctx, req.Query, req.After, req.Limit)
	}
	if action == "host_graph" {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if req.HideTraps {
			req.GraphOptions.ExcludedSites, e = w.reportTrapSites(ctx, r, slot, run.ID)
			if e != nil {
				return nil, e
			}
		}
		return store.Graph(ctx, req.GraphOptions)
	}
	rate := 0.0
	basis := "60s"
	state := run.State
	if supervisor != nil {
		supervisor.mu.Lock()
		if supervisor.control != nil && run.ID == supervisor.runID {
			frame := supervisor.control.snapshot()
			state = supervisor.status
			if frame.Fetch != nil && state == "running" {
				rate = frame.Fetch.Rates["attempts"]
			}
		}
		supervisor.mu.Unlock()
	}
	if state == "stopped" || run.State == "completed" || run.State == "failed" {
		basis = "average"
		if run.Elapsed > 0 && run.Summary != nil && run.Summary.Fetch != nil {
			rate = float64(run.Summary.Fetch.Totals.Attempts) / (float64(run.Elapsed) / float64(time.Second))
		}
	}
	backfilled, _ := store.Backfilled(ctx)
	backfillError, _ := store.Progress(ctx, "error")
	return map[string]interface{}{"run_id": run.ID, "state": state, "requests_per_second": rate, "rate_basis": basis, "counts": counts, "backfill_pending": counts.Partial && !backfilled, "backfill_error": backfillError}, nil
}
func (w *Workspace) backfillReport(crawlID, runID, path, statePath string, slot *crawlSlot) {
	defer w.background.Done()
	defer func() { w.mu.Lock(); delete(w.reportImports, path); w.mu.Unlock() }()
	// Open while deletion/startup ownership is held; no path is recreated after a
	// concurrent deletion has accepted the crawl.
	slot.mu.Lock()
	w.mu.Lock()
	r := w.records[crawlID]
	valid := r != nil && r.Deletion == nil
	w.mu.Unlock()
	if !valid {
		slot.mu.Unlock()
		return
	}
	s, e := report.Open(path, false)
	slot.mu.Unlock()
	if e != nil {
		return
	}
	defer s.Close()
	s.SetProtection(w.protection)
	s.Checkpoint(w.ctx, "records_state", "indexing")
	s.Checkpoint(w.ctx, "records_error", "")
	s.Checkpoint(w.ctx, "error", "")
	availableRecords := false
	counts, countsErr := s.Counts(w.ctx)
	if countsErr != nil {
		return
	}
	backfillGraph := counts.Partial
	finishedRecords := false
	defer func() {
		if !finishedRecords && w.ctx.Err() == nil {
			s.Checkpoint(context.Background(), "records_state", "error")
			s.Checkpoint(context.Background(), "records_error", "Saved-record indexing interrupted")
		}
	}()
	w.mu.Lock()
	var run CrawlRun
	for _, candidate := range r.Runs {
		if candidate.ID == runID {
			run = candidate
		}
	}
	w.mu.Unlock()
	a, e := prepareRunPipeline(w.runRoot(crawlID, runID), run)
	if e != nil {
		return
	}
	// Pages are idempotent, so an interrupted import safely replays on restart.
	for _, resource := range a.Resources {
		if !backfillGraph {
			continue
		}
		if resource.Type != "frontier_store" {
			continue
		}
		var p struct {
			Path string `json:"path"`
		}
		json.Unmarshal(resource.Parameters, &p)
		checkpointKey := "frontier:" + resource.Name
		cursor, _ := s.Progress(w.ctx, checkpointKey)
		if cursor == "done" {
			continue
		}
		for {
			if w.ctx.Err() != nil || !w.reportImportActive(crawlID) {
				return
			}
			slot.mu.Lock()
			var records []report.URL
			var next string
			var live interface {
				ReportPage(context.Context, string, int) ([]report.URL, string, error)
			}
			if slot.supervisor != nil {
				slot.supervisor.mu.Lock()
				control := slot.supervisor.control
				if slot.supervisor.runID != runID {
					control = nil
				}
				slot.supervisor.mu.Unlock()
				if control != nil {
					control.mu.Lock()
					if control.prepared != nil {
						live, _ = control.prepared.resources[resource.Name].(interface {
							ReportPage(context.Context, string, int) ([]report.URL, string, error)
						})
					}
					control.mu.Unlock()
				}
			}
			if live != nil {
				records, next, e = live.ReportPage(w.ctx, cursor, 2048)
			} else {
				records, next, e = frontier.ReadReportPage(w.ctx, p.Path, cursor, 2048)
			}
			slot.mu.Unlock()
			if e != nil {
				break
			}
			if e = s.Discover(w.ctx, records); e != nil {
				return
			}
			if next == "" {
				s.Checkpoint(w.ctx, checkpointKey, "done")
				break
			}
			if e = s.Checkpoint(w.ctx, checkpointKey, next); e != nil {
				return
			}
			cursor = next
		}
	}
	for _, worker := range historyOutputWorkers(a) {
		var params struct {
			Path string `json:"path"`
		}
		json.Unmarshal(worker.Parameters, &params)
		file, e := history.Open(filepath.Clean(params.Path))
		if e != nil {
			continue
		}
		availableRecords = true
		key := "records-v1:jsonl:" + worker.Name
		offsetText, _ := s.Progress(w.ctx, key)
		offset, _ := strconv.ParseInt(offsetText, 10, 64)
		coverage := map[string]int64{}
		coverageText, _ := s.Progress(w.ctx, key+":coverage")
		json.Unmarshal([]byte(coverageText), &coverage)

		info, statErr := file.Stat()
		if statErr != nil {
			file.Close()
			return
		}
		identity := savedFileIdentity(info)
		oldIdentity, _ := s.Progress(w.ctx, key+":identity")
		if oldIdentity != "" && oldIdentity != identity || offset > info.Size() {
			offset = 0
			coverage = map[string]int64{}
		}
		// Identity, cursor and coverage describe one source generation. A crash
		// must not pair the replacement identity with the old file's cursor.
		initialCoverage, _ := json.Marshal(coverage)
		if e = s.Checkpoints(w.ctx, map[string]string{key + ":identity": identity, key: strconv.FormatInt(offset, 10), key + ":coverage": string(initialCoverage)}); e != nil {
			file.Close()
			return
		}
		if _, e = file.Seek(offset, 0); e != nil {
			file.Close()
			return
		}
		reader := bufio.NewReaderSize(file, 64*1024)
		events := []report.Event{}
		records := []report.SavedRecord{}
		batchLines := 0
		flush := func() error {
			if err := s.ImportRecords(w.ctx, records); err != nil {
				return err
			}
			records = nil
			if e := s.Import(w.ctx, events); e != nil {
				return e
			}
			events = nil
			batchLines = 0
			payload, _ := json.Marshal(coverage)
			return s.Checkpoints(w.ctx, map[string]string{key: strconv.FormatInt(offset, 10), key + ":coverage": string(payload), "records_coverage": string(payload)})
		}
		for {
			line, n, readErr := boundedAnalysisLine(w.ctx, reader)
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				e = readErr
				file.Close()
				return
			}

			if w.ctx.Err() != nil || !w.reportImportActive(crawlID) {
				file.Close()
				return
			}
			offset += n
			batchLines++
			coverage["processed"]++
			if len(line) == 0 {
				coverage["oversized"]++
			} else if !json.Valid(line) {
				coverage["malformed"]++
			}
			decoded := false
			var envelope types.Message
			if json.Unmarshal(line, &envelope) == nil && envelope.MessageType == types.CompositeAnalysisType {
				var c message.CompositeAnalysis
				if json.Unmarshal(envelope.Message, &c) == nil {
					if _, _, normalizeErr := report.Normalize(c.URI); normalizeErr == nil && len(c.URI) <= 8192 && len(c.EffectiveURI) <= 8192 && (c.HTTPCode == 0 || c.HTTPCode >= 100 && c.HTTPCode <= 599) {
						decoded = true
						id := envelope.ID
						if id == "" {
							id = fmt.Sprintf("%s:%d", worker.Name, offset)
						}
						records = append(records, report.RecordFromAnalysis(id, c))
						if backfillGraph {
							events = append(events, report.Event{URL: report.URL{URI: c.URI, Origin: c.Origin}, Status: c.HTTPCode})
							base := c.URI
							if c.EffectiveURI != "" {
								base = c.EffectiveURI
								if c.HTTPCode > 0 && base != c.URI {
									events = append(events, report.Event{URL: report.URL{URI: base, Origin: c.URI}, Status: c.HTTPCode})
								}
							}
							var links []string
							if c.LoadPermissive("url", &links) {
								for _, link := range links {
									uri, err := frontier.Normalize(link, base)
									if err == nil && reportLinkAllowed(run.Definition, c, uri) {
										events = append(events, report.Event{URL: report.URL{URI: uri, Origin: base}})
									}
									if len(events) >= 2048 {
										if e = s.Import(w.ctx, events); e != nil {
											file.Close()
											return
										}
										events = nil
									}
								}
							}
						}
					}
				}
			}
			if len(line) > 0 && json.Valid(line) && !decoded {
				coverage["unavailable"]++
			}
			if batchLines >= 128 {
				if e = flush(); e != nil {
					file.Close()
					return
				}
			}
		}
		if e = flush(); e != nil {
			file.Close()
			return
		}

		e = nil
		file.Close()
		if e != nil {
			return
		}
		break
	}
	if !availableRecords {
		availableRecords = w.backfillIndexed(s, r, run, backfillGraph)
	}
	state := "ready"
	if !availableRecords {
		state = "unavailable"
	}
	if err, _ := s.Progress(w.ctx, "error"); err != "" {
		state = "error"
		s.Checkpoint(w.ctx, "records_error", err)
	}
	s.Checkpoint(w.ctx, "records_state", state)
	finishedRecords = true
	if backfillGraph {
		s.FinishBackfill(w.ctx)
	}
}

func (w *Workspace) reportImportActive(crawlID string) bool {
	if w.protection != nil && w.protection.HasUnfinished() {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.records[crawlID]
	return r != nil && r.Deletion == nil && !w.closing
}

func savedFileIdentity(info os.FileInfo) string {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
	}
	return info.Name()
}

// Custom pipelines retain their saved API storage path, including legacy runs.
// Guided compilation uses the run-owned state.json path.
func savedRunReportPath(root string, run CrawlRun) string {
	if run.Expert != nil {
		return run.Expert.Config.API.OperationsPath + ".report.sqlite"
	}
	return filepath.Join(root, "state.json") + ".report.sqlite"
}

// Called with the workspace mutex held. Existing imports finish normally;
// accepted conversion prevents another importer from starting in the gap.
func historyConversionActive(r *CrawlRecord) bool {
	for _, op := range r.Operations {
		if (op.Action == "text_remove" || op.Action == "history_convert" || op.Action == "frontier_migrate") && (op.State == "accepted" || op.State == "running") {
			return true
		}
	}
	return false
}

// Readers must release old source inodes before purge can verify physical cleanup.
func (w *Workspace) waitReportReaders(ctx context.Context) error {
	timer := time.NewTicker(10 * time.Millisecond)
	defer timer.Stop()
	for {
		w.mu.Lock()
		active := len(w.reportImports) > 0
		w.mu.Unlock()
		if !active {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}
