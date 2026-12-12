package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestConcurrentJSONLAppendsPreserveRetentionAndPurge(t *testing.T) {
	for _, retain := range []bool{false, true} {
		t.Run(fmt.Sprint(retain), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.jsonl")
			created, err := NewJSONLWorker(JSONLParams{Path: path})
			if err != nil {
				t.Fatal(err)
			}
			w := created.(*jsonlWorker)
			defer w.OnComplete()
			w.SetContentPolicy(retain, nil)
			var wg sync.WaitGroup
			errors := make(chan error, 32)
			for i := 0; i < 32; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: fmt.Sprintf("http://fixture.test/%d", i)}, Success: true, HTTPCode: 200, Timestamp: int64(i + 1)}, Features: map[string]interface{}{"text": "Harmless synthetic body.", "ngram": []string{"harmless synthetic"}, "title": "Synthetic title"}}
					m, err := types.NewMessage(c, types.CompositeAnalysisType)
					if err == nil {
						_, err = w.OnMessage(m)
					}
					errors <- err
				}(i)
			}
			wg.Wait()
			close(errors)
			for err := range errors {
				if err != nil {
					t.Fatal(err)
				}
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			scanner := bufio.NewScanner(f)
			seen := map[string]bool{}
			for scanner.Scan() {
				var m types.Message
				var c message.CompositeAnalysis
				if err := json.Unmarshal(scanner.Bytes(), &m); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(m.Message, &c); err != nil {
					t.Fatal(err)
				}
				if seen[c.URI] || content.HasBody(c) != retain || c.AnalysisEvidence == nil {
					t.Fatal("lost identity, retention or analysis evidence", c.URI)
				}
				seen[c.URI] = true
			}
			err = scanner.Err()
			f.Close()
			if err != nil || len(seen) != 32 {
				t.Fatal("missing committed records", len(seen), err)
			}
			if err := w.PurgeMatching(context.Background(), func(uri string) bool { return strings.HasPrefix(uri, "http://fixture.test/") }); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil || len(raw) != 0 {
				t.Fatal("purged records remained", len(raw), err)
			}
		})
	}
}
