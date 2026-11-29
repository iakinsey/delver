package application

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestLiveRetentionElasticsearch(t *testing.T) {
	address := os.Getenv("DELVER_ES_URL")
	if address == "" {
		t.Skip("DELVER_ES_URL must identify isolated Elasticsearch")
	}
	ctx := context.Background()
	client := &http.Client{}
	w, cid, rid := maintenanceFixture(t)
	app, e := CompileCrawl(w.runRoot(cid, rid), rid, w.records[cid].Definition)
	require.NoError(t, e)
	workers := []config.Worker{}
	for _, worker := range app.Workers {
		if worker.Type != "jsonl_sink" {
			workers = append(workers, worker)
		}
	}
	params, _ := json.Marshal(map[string]interface{}{"enabled": []string{"composite"}, "search_addresses": []string{address}})
	app.Workers = append(workers, config.Worker{Name: "index", Type: "transformer", Inbox: "results", Parameters: params})
	w.mu.Lock()
	w.records[cid].Runs[0].Expert = &app
	w.records[cid].Runs[0].LogsScoped = true
	require.NoError(t, w.saveLocked())
	w.mu.Unlock()
	post := func(method, path string, body interface{}) json.RawMessage {
		t.Helper()
		var raw []byte
		if body != nil {
			raw = mustContentJSON(t, body)
		}
		req, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(address, "/")+path, bytes.NewReader(raw))
		require.NoError(t, e)
		req.Header.Set("Content-Type", "application/json")
		response, e := client.Do(req)
		require.NoError(t, e)
		defer response.Body.Close()
		payload, e := io.ReadAll(response.Body)
		require.NoError(t, e)
		require.Less(t, response.StatusCode, 300, "HTTP %d: %s", response.StatusCode, string(payload))
		return payload
	}
	ids := []string{cid + "-first", cid + "-second"}
	for i, id := range ids {
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: fmt.Sprintf("http://fixture-%d.test/", i), RequestID: types.UUID(id)}, EffectiveURI: fmt.Sprintf("http://fixture-%d.test/", i), Success: true, HTTPCode: 200, Timestamp: int64(i + 1)}, Features: map[string]interface{}{"title": "Metadata", "text": "ordinary synthetic indexed body", "ngram": map[int][][]string{1: {{"ordinary"}}, 2: {{"ordinary", "synthetic"}}}, "opaque": json.Number("9007199254740993")}}
		var source map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(mustContentJSON(t, c), &source))
		source["delver_crawl_id"] = mustContentJSON(t, cid)
		source["delver_run_id"] = mustContentJSON(t, rid)
		post(http.MethodPut, "/composite/_doc/"+id+"?refresh=true", source)
	}
	unrelated := cid + "-unrelated"
	post(http.MethodPut, "/composite/_doc/"+unrelated+"?refresh=true", map[string]interface{}{"delver_crawl_id": cid, "delver_run_id": "other-run", "uri": "http://unrelated.test/", "features": map[string]interface{}{"text": "unrelated body", "ngram": map[int][][]string{2: {{"unrelated", "body"}}}}})
	defer func() {
		for _, id := range append(ids, unrelated) {
			req, _ := http.NewRequest(http.MethodDelete, strings.TrimRight(address, "/")+"/composite/_doc/"+id, nil)
			if response, e := client.Do(req); e == nil {
				response.Body.Close()
			}
		}
	}()
	workspaceCall(t, w, "text_prepare", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "es-prepare"})
	prepared := waitMaintenance(t, w, cid, "es-prepare")
	progress := prepared["maintenance"].(map[string]interface{})
	require.True(t, progress["record_parity_complete"].(bool))
	require.False(t, progress["shadow_complete"].(bool))
	require.Zero(t, progress["shadow_records"])
	require.EqualValues(t, 2, progress["records"])
	require.EqualValues(t, 2, progress["evaluable"])
	before := post(http.MethodGet, "/composite/_doc/"+ids[0], nil)
	require.Contains(t, string(before), "ordinary synthetic indexed body")
	workspaceCall(t, w, "text_remove", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "es-remove", "preparation": "es-prepare", "confirm": true, "inventory_complete": true})
	waitMaintenance(t, w, cid, "es-remove")
	for _, id := range ids {
		raw := post(http.MethodGet, "/composite/_doc/"+id, nil)
		require.NotContains(t, string(raw), "ordinary synthetic indexed body")
		var doc struct {
			Source struct {
				Features map[string]json.RawMessage `json:"features"`
				Evidence json.RawMessage            `json:"analysis_evidence"`
			} `json:"_source"`
		}
		require.NoError(t, json.Unmarshal(raw, &doc))
		require.NotContains(t, doc.Source.Features, "text")
		require.NotContains(t, doc.Source.Features, "ngram")
		require.JSONEq(t, "9007199254740993", string(doc.Source.Features["opaque"]))
		require.NotEmpty(t, doc.Source.Evidence)
	}
	unaffected := post(http.MethodGet, "/composite/_doc/"+unrelated, nil)
	require.Contains(t, string(unaffected), "unrelated body")
}
