package frontier

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

func TestReplayEvidenceCloneExcludesURLLifecycleAndSanitizesCurrentPolicy(t *testing.T) {
	ctx := context.Background()
	params := StoreParams{Path: filepath.Join(t.TempDir(), "source")}
	source, err := OpenStore(params)
	require.NoError(t, err)
	defer source.Close()
	for i, uri := range []string{"https://allowed.test/page", "https://blocked.test/page"} {
		require.NoError(t, source.Admit(ctx, message.FetcherRequest{URI: uri}))
		rows, _, err := source.Pending(ctx, "", 10)
		require.NoError(t, err)
		var c Candidate
		for _, candidate := range rows {
			if candidate.Request.URI == uri {
				c = candidate
			}
		}
		require.NoError(t, source.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200, ContentMD5: []string{"aabb", "ccdd"}[i], Header: http.Header{"Content-Type": []string{"text/html"}}}))
	}
	require.NoError(t, source.StageDiscovery(ctx, "do-not-copy-staging", []message.FetcherRequest{{URI: "https://later.test/page"}}))
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	cfg := policy.Configuration()
	entries := []protection.Entry{{Value: "blocked.test", Domain: true}}
	require.NoError(t, policy.Update(cfg.Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, cfg.Rules))
	destination := filepath.Join(t.TempDir(), "evidence")
	proof, err := source.CloneReplayEvidence(ctx, destination, policy, nil)
	require.NoError(t, err)
	require.True(t, proof.Complete)
	require.NotZero(t, proof.Records)
	params.Path = destination
	copied, err := OpenStore(params)
	require.NoError(t, err)
	defer copied.Close()
	match := protection.NewMatcher(entries, nil).Matches
	require.NoError(t, copied.VerifyNoMatches(ctx, match))
	require.NoError(t, copied.view(func(tx *badger.Txn) error {
		for _, prefix := range []string{"u/", "mc/url/", "staged/", "reserved/", "retry/"} {
			it := tx.NewIterator(badger.DefaultIteratorOptions)
			it.Seek([]byte(prefix))
			exists := it.ValidForPrefix([]byte(prefix))
			it.Close()
			require.False(t, exists, "copied lifecycle namespace %s", prefix)
		}
		_, err := tx.Get([]byte("site_reward/allowed.test"))
		require.NoError(t, err)
		_, err = tx.Get([]byte("site_reward/blocked.test"))
		require.ErrorIs(t, err, badger.ErrKeyNotFound)
		return nil
	}))
	before, err := source.Counts()
	require.NoError(t, err)
	require.EqualValues(t, 2, before["terminal_outcomes"])
	require.EqualValues(t, 1, before["deferred_discoveries"])
}
