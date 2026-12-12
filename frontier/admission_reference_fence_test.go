package frontier

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestAdmissionCannotRestorePurgedSourceReferences(t *testing.T) {
	for _, path := range []string{"single", "batch", "atomic"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			s := admissionStore(t, StoreParams{MaxPending: 4096})
			policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
			require.NoError(t, err)
			defer policy.Close()
			s.SetProtection(policy)
			requests := []message.FetcherRequest{{URI: "http://allowed.test/a", Origin: "http://blocked.test/source", ScopeRoot: "http://blocked.test/"}, {URI: "http://allowed.test/b", Origin: "http://blocked.test/source", ScopeRoot: "http://blocked.test/"}}
			require.NoError(t, s.StageDiscovery(ctx, "late-source", requests))
			entries := make([]discoveryEntry, len(requests))
			for n, r := range requests {
				entries[n] = discoveryEntry{request: r, key: fmt.Sprintf("staged/%x/%08d", sha256.Sum256([]byte("late-source")), n)}
			}
			_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
			require.ErrorIs(t, err, protection.ErrBlocked)
			match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
			require.NoError(t, s.PurgeMatching(ctx, match))
			require.NoError(t, s.VerifyNoMatches(ctx, match))
			switch path {
			case "single":
				for _, r := range requests {
					require.NoError(t, s.Admit(ctx, r))
				}
			case "batch":
				results, e := s.batchAdmissions(ctx, entries)
				require.NoError(t, e)
				require.Len(t, results, 2)
			case "atomic":
				count, handled, e := s.commitDiscoveryWindow(ctx, entries, "")
				require.NoError(t, e)
				require.True(t, handled)
				require.Equal(t, 2, count)
			}
			require.NoError(t, s.VerifyNoMatches(ctx, match), "an allowed destination must not restore a purged source/root")
			counts, err := s.Counts()
			require.NoError(t, err)
			require.EqualValues(t, 2, counts["admitted"], "keep allowed discoveries")
		})
	}
}

func TestAdmissionReferencePreparationCacheCannotBypassLateBlock(t *testing.T) {
	s := admissionStore(t, StoreParams{})
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	s.SetProtection(policy)
	cache := map[string]error{}
	r := message.FetcherRequest{URI: "http://allowed.test/", Origin: "http://blocked.test/"}
	_, err = s.admissionReferences(&r, cache)
	require.NoError(t, err)
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	refs, err := s.admissionReferences(&r, cache)
	require.NoError(t, err)
	called := false
	err = policy.GuardMany(uniqueAdmissionReferences(refs), func() error { called = true; return nil })
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.False(t, called)
}
