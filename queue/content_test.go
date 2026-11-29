package queue

import (
	"encoding/json"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestDurableQueueRetentionAndReplayOutputs(t *testing.T) {
	root := t.TempDir()
	q := NewFileQueue(FileQueueParams{Name: "fixture", Path: root + "/pending", DlqPath: root + "/failed", MaxAttempts: 3}).(*fileQueue)
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/", RequestID: "delivery"}}, Features: map[string]interface{}{"text": "private synthetic body", "ngram": map[int][][]string{1: {{"private"}}, 2: {{"private", "synthetic"}}}, "title": "Allowed title"}}
	m, err := types.NewMessage(c, types.CompositeAnalysisType)
	require.NoError(t, err)
	q.SetContentPolicy(ContentPolicy{Retain: true, Repeated: repetition.Default()})
	require.NoError(t, q.Put(m, 0))
	first, err := q.next()
	require.NoError(t, err)
	original, err := os.ReadFile(filepath.Join(q.path, first.DeliveryID) + claimedSuffix)
	require.NoError(t, err)
	require.Contains(t, string(original), "private synthetic body")
	q.SetContentPolicy(ContentPolicy{Repeated: repetition.Default()})
	unchanged, err := os.ReadFile(filepath.Join(q.path, first.DeliveryID) + claimedSuffix)
	require.NoError(t, err)
	require.Equal(t, original, unchanged)
	require.NoError(t, q.SaveOutputs(*first, []types.Message{m}))
	outputs, found, err := q.LoadOutputs(*first)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, outputs, 1)
	require.NotContains(t, string(outputs[0].Message), "private synthetic body")
	require.NotContains(t, string(outputs[0].Message), `"ngram"`)
	require.NoError(t, q.Put(m, 0))
	second, err := q.next()
	require.NoError(t, err)
	var clean message.CompositeAnalysis
	require.NoError(t, json.Unmarshal(second.Message, &clean))
	require.NotContains(t, clean.Features, "text")
	require.NotContains(t, clean.Features, "ngram")
	require.Equal(t, "Allowed title", clean.Features["title"])
	require.NotNil(t, clean.AnalysisEvidence)
}
