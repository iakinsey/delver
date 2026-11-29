package application

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/errs"
	"sort"
)

type recordCursor struct {
	Time   int64  `json:"time"`
	Key    string `json:"key"`
	Run    string `json:"run"`
	Filter string `json:"filter"`
}
type recordPage struct {
	Rows     []report.SavedRecord `json:"rows"`
	Indexing interface{}          `json:"indexing"`
}

func (w *Workspace) handleRecords(ctx context.Context, r *CrawlRecord, slot *crawlSlot, raw json.RawMessage) (interface{}, error) {
	var req struct {
		report.RecordQuery
		RunID   string `json:"run_id"`
		AllRuns bool   `json:"all_runs"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if req.AllRuns && req.RunID != "" {
		return nil, errs.NewRequestError("select one run or all runs")
	}
	if len(req.After) > 1024 {
		return nil, errs.NewRequestError("invalid records cursor")
	}
	if err := req.RecordQuery.Validate(); err != nil {
		return nil, errs.NewRequestError(err.Error())
	}
	hashReq := req
	hashReq.After = ""
	hashReq.Limit = 0
	b, _ := json.Marshal(hashReq)
	filter := fmt.Sprintf("%x", sha256.Sum256(b))
	var cursor recordCursor
	if req.After != "" {
		b, err := base64.RawURLEncoding.DecodeString(req.After)
		if err != nil || json.Unmarshal(b, &cursor) != nil || cursor.Filter != filter || cursor.Time < 0 || len(cursor.Key) != 64 {
			return nil, errs.NewRequestError("invalid records cursor")
		}
	}
	w.mu.Lock()
	runs := []string{}
	for _, run := range r.Runs {
		if req.AllRuns || req.RunID == "" || req.RunID == run.ID {
			runs = append(runs, run.ID)
		}
	}
	w.mu.Unlock()
	if !req.AllRuns && len(runs) > 1 {
		runs = runs[len(runs)-1:]
	}
	if len(runs) == 0 {
		if req.RunID != "" {
			return nil, errs.NewRequestError("run not found")
		}
		return map[string]interface{}{"rows": []report.SavedRecord{}, "indexing": []interface{}{}}, nil
	}
	runChoices := []map[string]interface{}{}
	w.mu.Lock()
	for _, run := range r.Runs {
		runChoices = append(runChoices, map[string]interface{}{"id": run.ID, "created": run.Created, "state": run.State})
	}
	w.mu.Unlock()
	rows := []report.SavedRecord{}
	indexing := []interface{}{}
	for _, runID := range runs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		q := req.RecordQuery
		q.AfterTime = cursor.Time
		q.AfterKey = cursor.Key
		q.EqualKey = runID < cursor.Run
		body, _ := json.Marshal(struct {
			report.RecordQuery
			RunID string `json:"run_id"`
			Time  int64  `json:"cursor_time"`
			Key   string `json:"cursor_key"`
			Equal bool   `json:"cursor_equal"`
		}{q, runID, q.AfterTime, q.AfterKey, q.EqualKey})
		value, err := w.handleReport(ctx, r, slot, "records_page", body)
		if err != nil {
			return nil, err
		}
		page := value.(recordPage)
		indexing = append(indexing, map[string]interface{}{"run_id": runID, "status": page.Indexing})
		for _, record := range page.Rows {
			record.RunID = runID
			rows = append(rows, record)
		}
		sort.Slice(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if a.Timestamp != b.Timestamp {
				return a.Timestamp > b.Timestamp
			}
			if a.Key != b.Key {
				return a.Key > b.Key
			}
			return a.RunID > b.RunID
		})
		if len(rows) > req.Limit+1 {
			rows = rows[:req.Limit+1]
		}
	}
	next := ""
	if len(rows) > req.Limit {
		rows = rows[:req.Limit]
		last := rows[len(rows)-1]
		b, _ := json.Marshal(recordCursor{last.Timestamp, last.Key, last.RunID, filter})
		next = base64.RawURLEncoding.EncodeToString(b)
	}
	return publicValue(map[string]interface{}{"rows": rows, "next": next, "indexing": indexing, "runs": runChoices}), nil
}
