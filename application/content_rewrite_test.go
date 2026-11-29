package application

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"io"
	"testing"
)

func TestPreparedHistoryAtomicRemovalAndReplayIdentity(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "compressed"}[compressed], func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			p, e := protection.Open(root + "/protection.sqlite")
			require.NoError(t, e)
			defer p.Close()
			ledger, e := report.Open(root+"/report.sqlite", false)
			require.NoError(t, e)
			defer ledger.Close()
			require.NoError(t, ledger.EnsureContentRetention(ctx))
			path := root + "/results.jsonl"
			writer, e := history.NewWriter(path, history.Options{})
			require.NoError(t, e)
			var offset int64
			for i := 0; i < 4; i++ {
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/", RequestID: "retained-delivery"}}, Features: map[string]interface{}{"text": "synthetic stored body", "ngram": map[int][][]string{2: {{"synthetic", "stored"}}}, "title": "Metadata title"}}
				raw, e := json.Marshal(types.Message{MessageType: types.CompositeAnalysisType, Message: mustContentJSON(t, c)})
				require.NoError(t, e)
				raw = append(raw, '\n')
				proof, e := content.Compare(raw, repetition.Default(), p)
				require.NoError(t, e)
				require.NoError(t, ledger.CommitContentRetention(ctx, "job", nil, []report.ContentReceipt{{Source: path, Position: offset, Proof: proof}}))
				offset += int64(len(raw))
				require.NoError(t, writer.Append(raw))
			}
			if compressed {
				require.NoError(t, writer.Convert(ctx, history.Options{}, nil))
			}
			require.NoError(t, writer.Close())
			require.NoError(t, rewritePreparedHistory(ctx, path, "job", ledger, repetition.Default(), p, nil, nil))
			require.NoError(t, verifyRewrittenHistory(ctx, path, "job", ledger, nil))
			require.Equal(t, compressed, history.Segmented(path), "removal must preserve the selected history format")
			require.NoError(t, rewritePreparedHistory(ctx, path, "job", ledger, repetition.Default(), p, nil, nil), "a completed replacement must be recoverable without the old byte offsets")
			f, e := history.Open(path)
			require.NoError(t, e)
			raw, e := io.ReadAll(f)
			require.NoError(t, e)
			f.Close()
			require.NotContains(t, string(raw), "synthetic stored body")
			require.NotContains(t, string(raw), `"ngram"`)
			require.Contains(t, string(raw), "Metadata title")
		})
	}
}

func TestPreparedHistoryCancellationAndMissingReceiptLeaveContentReadable(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		for _, fault := range []string{"cancel", "missing-receipt"} {
			t.Run(fmt.Sprintf("%v/%s", compressed, fault), func(t *testing.T) {
				ctx := context.Background()
				root := t.TempDir()
				p, e := protection.Open(root + "/policy.sqlite")
				require.NoError(t, e)
				defer p.Close()
				ledger, e := report.Open(root+"/report.sqlite", false)
				require.NoError(t, e)
				defer ledger.Close()
				require.NoError(t, ledger.EnsureContentRetention(ctx))
				path := root + "/results.jsonl"
				writer, e := history.NewWriter(path, history.Options{})
				require.NoError(t, e)
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}}, Features: map[string]interface{}{"text": "synthetic source must survive failure", "ngram": [][]string{{"synthetic", "source"}}}}
				raw := append(mustContentJSON(t, types.Message{MessageType: types.CompositeAnalysisType, Message: mustContentJSON(t, c)}), '\n')
				require.NoError(t, writer.Append(raw))
				if compressed {
					require.NoError(t, writer.Convert(ctx, history.Options{}, nil))
				}
				require.NoError(t, writer.Close())
				if fault != "missing-receipt" {
					proof, e := content.Compare(raw, repetition.Default(), p)
					require.NoError(t, e)
					require.NoError(t, ledger.CommitContentRetention(ctx, "job", nil, []report.ContentReceipt{{Source: path, Position: 0, Proof: proof}}))
				}
				e = rewritePreparedHistory(ctx, path, "job", ledger, repetition.Default(), p, nil, func(int64) error { return context.Canceled })
				require.Error(t, e)
				reader, e := history.Open(path)
				require.NoError(t, e)
				remaining, e := io.ReadAll(reader)
				require.NoError(t, e)
				reader.Close()
				require.Equal(t, raw, remaining)
				require.Equal(t, compressed, history.Segmented(path))
			})
		}
	}
}
