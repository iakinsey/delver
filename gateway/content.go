package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/elastic/go-elasticsearch/v7"
	"io"
	"time"
)

type StoredAnalysis struct {
	ID          string          `json:"_id"`
	Index       string          `json:"_index"`
	Source      json.RawMessage `json:"_source"`
	Sequence    int64           `json:"_seq_no"`
	PrimaryTerm int64           `json:"_primary_term"`
}

// WalkStoredAnalyses reads complete, explicitly crawl/run-owned source records.
// It neither fetches destinations nor searches unscoped legacy documents.
func WalkStoredAnalyses(ctx context.Context, addresses []string, crawl, run string, consume func([]StoredAnalysis) error) error {
	if crawl == "" || run == "" {
		return fmt.Errorf("crawl and run identities required")
	}
	client, e := elasticsearch.NewClient(elasticsearch.Config{Addresses: addresses})
	if e != nil {
		return e
	}
	ref, e := client.Indices.Refresh(client.Indices.Refresh.WithContext(ctx), client.Indices.Refresh.WithIndex("composite"), client.Indices.Refresh.WithIgnoreUnavailable(true))
	if e != nil {
		return e
	}
	var refresh struct {
		Shards struct {
			Failed int `json:"failed"`
		} `json:"_shards"`
	}
	if ref.IsError() {
		ref.Body.Close()
		return fmt.Errorf("Elasticsearch retention refresh HTTP %d", ref.StatusCode)
	}
	e = json.NewDecoder(ref.Body).Decode(&refresh)
	ref.Body.Close()
	if e != nil {
		return e
	}
	if refresh.Shards.Failed != 0 {
		return fmt.Errorf("Elasticsearch retention refresh incomplete")
	}
	query := map[string]interface{}{"size": 32, "seq_no_primary_term": true, "sort": []string{"_doc"}, "query": map[string]interface{}{"bool": map[string]interface{}{"filter": []interface{}{protectionOwnerQuery("delver_crawl_id", crawl), protectionOwnerQuery("delver_run_id", run)}}}}
	raw, _ := json.Marshal(query)
	response, e := client.Search(client.Search.WithContext(ctx), client.Search.WithIndex("composite"), client.Search.WithBody(bytes.NewReader(raw)), client.Search.WithScroll(time.Minute), client.Search.WithIgnoreUnavailable(true))
	if e != nil {
		return e
	}
	scroll := ""
	defer func() {
		if scroll != "" {
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			result, e := client.ClearScroll(client.ClearScroll.WithContext(c), client.ClearScroll.WithScrollID(scroll))
			if e == nil {
				result.Body.Close()
			}
		}
	}()
	for {
		if response.IsError() {
			response.Body.Close()
			return fmt.Errorf("Elasticsearch retention search HTTP %d", response.StatusCode)
		}
		var page struct {
			Scroll   string `json:"_scroll_id"`
			TimedOut bool   `json:"timed_out"`
			Shards   struct {
				Failed int `json:"failed"`
			} `json:"_shards"`
			Hits struct {
				Rows []StoredAnalysis `json:"hits"`
			} `json:"hits"`
		}
		e = json.NewDecoder(io.LimitReader(response.Body, 128<<20)).Decode(&page)
		response.Body.Close()
		if e != nil {
			return fmt.Errorf("invalid or oversized Elasticsearch retention response")
		}
		if page.Scroll != "" {
			scroll = page.Scroll
		}
		if page.TimedOut || page.Shards.Failed != 0 {
			return fmt.Errorf("Elasticsearch retention search incomplete")
		}
		if len(page.Hits.Rows) == 0 {
			return nil
		}
		if e = consume(page.Hits.Rows); e != nil {
			return e
		}
		if scroll == "" {
			return fmt.Errorf("Elasticsearch retention cursor missing")
		}
		response, e = client.Scroll(client.Scroll.WithContext(ctx), client.Scroll.WithScrollID(scroll), client.Scroll.WithScroll(time.Minute))
		if e != nil {
			return e
		}
	}
}

// ReplaceStoredAnalysis uses optimistic concurrency and retains the original ID.
func ReplaceStoredAnalysis(ctx context.Context, addresses []string, original StoredAnalysis, source json.RawMessage) error {
	if original.Index != "composite" || original.ID == "" || original.PrimaryTerm < 1 {
		return fmt.Errorf("invalid stored-analysis identity")
	}
	client, e := elasticsearch.NewClient(elasticsearch.Config{Addresses: addresses})
	if e != nil {
		return e
	}
	response, e := client.Index(original.Index, bytes.NewReader(source), client.Index.WithContext(ctx), client.Index.WithDocumentID(original.ID), client.Index.WithIfSeqNo(int(original.Sequence)), client.Index.WithIfPrimaryTerm(int(original.PrimaryTerm)))
	if e != nil {
		return e
	}
	defer response.Body.Close()
	if response.IsError() {
		return fmt.Errorf("Elasticsearch retention write HTTP %d", response.StatusCode)
	}
	return nil
}
