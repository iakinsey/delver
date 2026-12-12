package frontier

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
)

func evidenceLogicalState(t testing.TB, s *Store) map[string]string {
	state := analysisLogicalState(t, s)
	for key := range state {
		if !(strings.HasPrefix(key, "trap/") || strings.HasPrefix(key, "repeated/")) || strings.HasPrefix(key, "trap/evidence-receipt/") {
			delete(state, key)
		}
	}
	return state
}

func TestEvidenceAccumulatorMatchesExistingDetectorsWithoutURLOutcomes(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"off", "observe", "deprioritize"} {
		for _, gateway := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/gateway=%v", mode, gateway), func(t *testing.T) {
				legacy, native := analysisFixture(t, mode), analysisFixture(t, mode)
				for i := 0; i < 12; i++ {
					host := fmt.Sprintf("source-%d.test", i)
					c, links := analysisMessage(t, legacy, host, 1, gateway)
					other, _ := analysisMessage(t, native, host, 1, gateway)
					require.Equal(t, c, other)
					want, err := legacy.AccumulateAnalysis(ctx, host, c, links)
					require.NoError(t, err)
					got, err := native.AccumulateEvidence(ctx, host, other, links, true)
					require.NoError(t, err)
					require.Equal(t, want, got)
					require.Equal(t, evidenceLogicalState(t, legacy), evidenceLogicalState(t, native))
					counts, err := native.Counts()
					require.NoError(t, err)
					require.Zero(t, counts["terminal_outcomes"], "evidence store took ownership of URL completion")
					before := analysisLogicalState(t, native)
					_, err = native.AccumulateEvidence(ctx, host, other, links, true)
					require.NoError(t, err)
					require.Equal(t, before, analysisLogicalState(t, native), "delivery replay appended duplicate evidence")
				}
			})
		}
	}
}

func TestEvidenceReceiptsArePurgedAndCannotReappear(t *testing.T) {
	s := analysisFixture(t, "deprioritize")
	p, err := protection.Open(t.TempDir() + "/protection.sqlite")
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	c, links := analysisMessage(t, s, "source.test", 1, false)
	_, err = s.AccumulateEvidence(context.Background(), "delivery", c, links, true)
	require.NoError(t, err)
	require.NoError(t, p.Update(p.Configuration().Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Domain: true, Value: "source.test"}}}}, p.Configuration().Rules))
	match := protection.NewMatcher(nil, []protection.Target{{Site: "source.test"}}).Matches
	require.NoError(t, p.WaitWrites(context.Background()))
	require.NoError(t, s.PurgeMatching(context.Background(), match))
	require.NoError(t, s.VerifyNoMatches(context.Background(), match))
	for key := range analysisLogicalState(t, s) {
		require.False(t, strings.HasPrefix(key, "trap/evidence-receipt/source.test/"))
	}
	_, err = s.AccumulateEvidence(context.Background(), "delivery", c, links, true)
	require.ErrorIs(t, err, protection.ErrBlocked)
}

func TestEvidenceRetryDispositionAndCommittedQueries(t *testing.T) {
	ctx := context.Background()
	legacy, native := analysisFixture(t, "observe"), analysisFixture(t, "observe")
	legacy.params.Retry = retryParams(t.TempDir()).Retry
	native.params.Retry = legacy.params.Retry
	native.EnableEvidenceOwner()
	c, links := analysisMessage(t, legacy, "retry.test", 1, false)
	other, _ := analysisMessage(t, native, "retry.test", 1, false)
	c.Success = false
	c.HTTPCode = 503
	c.Retryable = true
	c.FailureClass = "server_error"
	other = c
	_, err := legacy.AccumulateAnalysis(ctx, "failed", c, links)
	require.NoError(t, err)
	_, err = native.AccumulateEvidence(ctx, "failed", other, links, false)
	require.NoError(t, err)
	require.Equal(t, evidenceLogicalState(t, legacy), evidenceLogicalState(t, native), "retry incorrectly recorded repeated-page evidence")
	id, _, err := native.EvidenceSource(ctx, c.URI)
	require.NoError(t, err)
	require.Zero(t, id)
	// A subsequent successful, terminal outcome supplies profile evidence. The
	// committed query view must see it before the accumulation call returns.
	c.Success = true
	c.HTTPCode = 200
	c.Retryable = false
	c.FailureClass = ""
	_, err = native.AccumulateEvidence(ctx, "success", c, links, true)
	require.NoError(t, err)
	id, repeated, err := native.EvidenceSource(ctx, c.URI)
	require.NoError(t, err)
	require.Positive(t, id)
	require.False(t, repeated, "observe mode changed scheduling priority")
	_, err = native.AccumulateEvidence(ctx, "success", c, links, false)
	require.Error(t, err, "an inconsistent durable outcome receipt was ignored")
}
