package report

import (
	"context"
	"encoding/json"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestContentComparisonReceiptsReplayAndPurge(t *testing.T) {
	ctx := context.Background()
	p, e := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer p.Close()
	s, e := Open(t.TempDir()+"/report.sqlite", false)
	require.NoError(t, e)
	defer s.Close()
	s.SetProtection(p)
	require.NoError(t, s.EnsureContentRetention(ctx))
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}}, Features: map[string]interface{}{"text": "Synthetic body", "ngram": [][]string{{"synthetic", "body"}}}}
	m, e := types.NewMessage(c, types.CompositeAnalysisType)
	require.NoError(t, e)
	raw, e := json.Marshal(m)
	require.NoError(t, e)
	proof, e := content.Compare(raw, repetition.Default(), p)
	require.NoError(t, e)
	receipts := []ContentReceipt{{Source: "result", Position: 0, Proof: proof}}
	require.NoError(t, s.CommitContentRetention(ctx, "job", map[string]interface{}{"offset": 100}, receipts))
	require.NoError(t, s.CommitContentRetention(ctx, "job", map[string]interface{}{"offset": 100}, receipts))
	copy, e := s.ContentRetentionReceipt(ctx, "job", "result", 0)
	require.NoError(t, e)
	require.Equal(t, proof, copy)
	receipts[0].Proof.InputSHA256 = "changed"
	require.Error(t, s.CommitContentRetention(ctx, "job", map[string]interface{}{"offset": 200}, receipts))
	checkpoint, e := s.LoadContentRetention(ctx, "job")
	require.NoError(t, e)
	require.JSONEq(t, `{"offset":100}`, string(checkpoint))
	require.NoError(t, s.PurgeSite(ctx, "fixture.test"))
	_, e = s.ContentRetentionReceipt(ctx, "job", "result", 0)
	require.Error(t, e)
	_, e = s.LoadContentRetention(ctx, "job")
	require.Error(t, e)
}
