package gateway

import (
	"context"
	"encoding/json"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRetentionIndexedFailuresAreVisibleAndRetryable(t *testing.T) {
	status := http.StatusConflict
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/" {
			_, _ = w.Write([]byte(`{"version":{"number":"7.17.1"},"tagline":"You Know, for Search"}`))
			return
		}
		requests++
		require.Equal(t, "7", r.URL.Query().Get("if_seq_no"))
		require.Equal(t, "2", r.URL.Query().Get("if_primary_term"))
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"result":"updated"}`))
	}))
	defer server.Close()
	record := StoredAnalysis{Index: "composite", ID: "stable", Sequence: 7, PrimaryTerm: 2}
	for _, failure := range []int{http.StatusConflict, http.StatusServiceUnavailable} {
		status = failure
		require.Error(t, ReplaceStoredAnalysis(context.Background(), []string{server.URL}, record, json.RawMessage(`{"uri":"http://fixture.test"}`)))
	}
	status = http.StatusOK
	require.NoError(t, ReplaceStoredAnalysis(context.Background(), []string{server.URL}, record, json.RawMessage(`{"uri":"http://fixture.test"}`)))
	require.GreaterOrEqual(t, requests, 3)
}

func TestRetentionIndexedIncompleteSearchCannotPass(t *testing.T) {
	for _, response := range []string{`{"timed_out":true,"hits":{"hits":[]}}`, `{"_shards":{"failed":1},"hits":{"hits":[]}}`, `{"hits":`} {
		t.Run(response, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Elastic-Product", "Elasticsearch")
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/" {
					_, _ = w.Write([]byte(`{"version":{"number":"7.17.1"},"tagline":"You Know, for Search"}`))
					return
				}
				if r.URL.Path == "/composite/_refresh" {
					_, _ = w.Write([]byte(`{"_shards":{"failed":0}}`))
					return
				}
				_, _ = w.Write([]byte(response))
			}))
			defer server.Close()
			require.Error(t, WalkStoredAnalyses(context.Background(), []string{server.URL}, "crawl", "run", func([]StoredAnalysis) error { t.Fatal("incomplete search delivered records"); return nil }))
		})
	}
}
