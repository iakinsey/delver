package extractor

import (
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/resource/objectstore"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractionPreparesEvidenceBeforeBothDeliveryPaths(t *testing.T) {
	for _, retain := range []bool{false, true} {
		t.Run(fmt.Sprint(retain), func(t *testing.T) {
			root := t.TempDir()
			p, e := protection.Open(root + "/policy.sqlite")
			require.NoError(t, e)
			defer p.Close()
			store := objectstore.NewFilesystemObjectStore(objectstore.FilesystemObjectStoreParams{Path: root + "/objects"})
			key := types.NewV4()
			_, e = store.Put(key, strings.NewReader(`<html><title>Metadata title</title><body><p>Ordinary synthetic content has enough words for configured ngram extraction.</p><a href="http://neighbor.test/">Destination</a></body></html>`))
			require.NoError(t, e)
			output := queue.NewFileQueue(queue.FileQueueParams{Name: "results", Path: root + "/results", DlqPath: root + "/failed", MaxAttempts: 3})
			cfg := config.LoadConfig()
			cfg.RetainTextContent = retain
			cfg.HTTPClient.Protection = p
			s := NewCompositeExtractorWorkerWithConfig(CompositeArgs{ObjectStore: store, TransformerQueue: output, Enabled: []string{"text", "url", "title", "ngram"}}, cfg)
			meta := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/", RequestID: "delivery"}, StoreKey: key, Success: true, HTTPCode: 200, EffectiveURI: "http://fixture.test/"}
			raw, e := json.Marshal(meta)
			require.NoError(t, e)
			result, e := s.OnMessage(types.Message{ID: "delivery", Message: raw})
			require.NoError(t, e)
			returned := result.(message.CompositeAnalysis)
			require.NotNil(t, returned.AnalysisEvidence)
			require.Equal(t, retain, returned.Has("text"))
			require.Equal(t, retain, returned.Has("ngram"))
			if retain {
				require.NotEmpty(t, returned.Features["ngram"])
			}
			files, e := os.ReadDir(root + "/results")
			require.NoError(t, e)
			require.Len(t, files, 1)
			persisted, e := os.ReadFile(filepath.Join(root, "results", files[0].Name()))
			require.NoError(t, e)
			var envelope types.Message
			require.NoError(t, json.Unmarshal(persisted, &envelope))
			var saved message.CompositeAnalysis
			require.NoError(t, json.Unmarshal(envelope.Message, &saved))
			require.Equal(t, retain, saved.Has("text"))
			require.Equal(t, retain, saved.Has("ngram"))
			require.NotNil(t, saved.AnalysisEvidence)
			require.Equal(t, "Metadata title", saved.Features["title"])
			require.NoError(t, s.(interface{ OnCommit(types.Message) error }).OnCommit(types.Message{Message: raw}))
		})
	}
}
