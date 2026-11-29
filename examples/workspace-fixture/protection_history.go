package main

// Synthetic legacy records exercise the actual retrospective maintenance path.
import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func protectionHistoryFixture(root string, workspace *application.Workspace) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "POST required", 405)
			return
		}
		var req struct {
			CrawlID string `json:"crawl_id"`
		}
		if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); e != nil {
			http.Error(w, "invalid fixture", 400)
			return
		}
		raw, _ := json.Marshal(map[string]string{"crawl_id": req.CrawlID})
		value, e := workspace.HandleCrawls(r.Context(), "detail", raw)
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		raw, _ = json.Marshal(value)
		var record struct {
			ID   string `json:"id"`
			Runs []struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"runs"`
		}
		if e = json.Unmarshal(raw, &record); e != nil || len(record.Runs) == 0 {
			http.Error(w, "run required", 400)
			return
		}
		run := record.Runs[len(record.Runs)-1]
		if run.State != "completed" && run.State != "stopped" {
			http.Error(w, "settled run required", 400)
			return
		}
		path := filepath.Join(root, "crawls", record.ID, "runs", run.ID, "results.jsonl")
		file, e := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
		if e != nil {
			http.Error(w, e.Error(), 500)
			return
		}
		defer file.Close()
		writer := bufio.NewWriter(file)
		for n := 0; n < 260; n++ {
			uri, text := fmt.Sprintf("http://control-history.test/%d", n), "ordinary synthetic retained content"
			for k, position := range []int{0, 129, 259} {
				if n == position {
					uri, text = fmt.Sprintf("http://batch-protection-%d.test/", k), "synthetic block indicator"
				}
			}
			c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(fmt.Sprintf("historical-protection-%d", n))}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{"text": text, "ngram": []string{"synthetic retained"}, "title": "Fixture"}}
			m, e := types.NewMessage(c, types.CompositeAnalysisType)
			if e == nil {
				e = json.NewEncoder(writer).Encode(m)
			}
			if e != nil {
				http.Error(w, "fixture write failed", 500)
				return
			}
		}
		if e = writer.Flush(); e == nil {
			e = file.Sync()
		}
		if e != nil {
			http.Error(w, "fixture flush failed", 500)
			return
		}
		w.WriteHeader(204)
	}
}
