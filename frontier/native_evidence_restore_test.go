package frontier

import (
	"context"
	"encoding/json"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
)

func TestNativeEvidenceRestorePreservesLargeIDsExemptionsAndPolicy(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	initial, e := OpenStore(params)
	require.NoError(t, e)
	require.NoError(t, initial.Close())
	source, e := OpenMigrationSource(params)
	require.NoError(t, e)
	defer source.Close()
	policy, e := protection.Open(filepath.Join(t.TempDir(), "protection.sqlite"))
	require.NoError(t, e)
	defer policy.Close()
	source.SetProtection(policy)
	const id = int64(9007199254740993)
	p := repeatedPage{ID: id, URI: "http://source.test/page", Site: "source.test", Family: "family"}
	raw, e := json.Marshal(p)
	require.NoError(t, e)
	f, e := json.Marshal(repetition.FamilyState{Family: repetition.Family{ID: "family", Exempt: true, SupportSites: 3}})
	require.NoError(t, e)
	rows := []ReplayDetectorRecord{{Key: "repeated/page/hash", Value: raw}, {Key: "repeated/family/family", Value: f}}
	for n := 0; n < 2; n++ {
		require.NoError(t, source.RestoreNativeEvidence(ctx, "restore", "page", rows))
	}
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var got repeatedPage
		require.NoError(t, read(tx, rows[0].Key, &got))
		require.Equal(t, id, got.ID)
		var family repeatedFamily
		require.NoError(t, read(tx, rows[1].Key, &family))
		require.True(t, family.Exempt)
		var sequence int64
		require.NoError(t, read(tx, "repeated/source_sequence", &sequence))
		require.Equal(t, id, sequence)
		return nil
	}))
	rows[0].Value = json.RawMessage(`{"body":"undeclared"}`)
	require.Error(t, source.RestoreNativeEvidence(ctx, "restore", "unknown", rows))
	rows[0].Value = raw
	_, e = policy.Trigger(p.URI, "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	require.ErrorIs(t, source.RestoreNativeEvidence(ctx, "restore", "late-block", rows), protection.ErrBlocked)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, source.RestoreNativeEvidence(canceled, "restore", "cancelled", rows), context.Canceled)
}

func TestNativeEvidenceRestoreAndPurgeCompletionReceipts(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: t.TempDir()}
	initial, e := OpenStore(params)
	require.NoError(t, e)
	require.NoError(t, initial.Close())
	source, e := OpenMigrationSource(params)
	require.NoError(t, e)
	defer source.Close()
	policy, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, e)
	defer policy.Close()
	source.SetProtection(policy)
	m, e := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://receipt.test/page", RequestID: "request"}, StoreKey: "body"}, types.FetcherResponseType)
	require.NoError(t, e)
	c, e := message.NewAnalysisCompletion(m, strings.Repeat("a", 64))
	require.NoError(t, e)
	c.CompletedAt = 1
	raw, e := json.Marshal(c)
	require.NoError(t, e)
	key := message.AnalysisCompletionPrefix + c.Key
	rows := []ReplayDetectorRecord{{Key: key, Value: raw}}
	require.NoError(t, source.RestoreNativeEvidence(ctx, "restore", "receipts", rows))
	require.NoError(t, source.store.view(func(tx *badger.Txn) error {
		var got message.AnalysisCompletion
		require.NoError(t, read(tx, key, &got))
		require.Equal(t, c, got)
		return nil
	}))
	match := func(uri string) bool { return uri == c.URI }
	require.Error(t, source.store.VerifyNoMatches(ctx, match))
	require.NoError(t, source.store.PurgeMatching(ctx, match))
	require.NoError(t, source.store.VerifyNoMatches(ctx, match))
}
