package protection

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplayPolicyPreservesEnforcementAndRulesWithoutJobOwnership(t *testing.T) {
	p, err := Open(filepath.Join(t.TempDir(), "source.sqlite"))
	require.NoError(t, err)
	_, _ = p.Trigger("http://blocked.example.test/", "fixture", "crawl", "run", 0)
	configuration, destinations := p.Configuration(), p.RecoveryPolicy()
	require.NoError(t, p.Close())
	path := filepath.Join(t.TempDir(), "replay.sqlite")
	require.NoError(t, CreateReplayPolicy(path, configuration, destinations))
	r, err := Open(path)
	require.NoError(t, err)
	defer r.Close()
	require.Equal(t, destinations.Digest, r.RecoveryPolicy().Digest)
	require.Equal(t, configuration.Rules, r.Configuration().Rules)
	require.ErrorIs(t, r.Check("http://blocked.example.test/path"), ErrBlocked)
	require.NoError(t, r.Check("http://unrelated.example.org/"))
	require.Empty(t, r.Configuration().RecoveryCopies)
	for _, incident := range r.Incidents() {
		require.Equal(t, "completed", incident.State)
		require.Nil(t, incident.Cleanup)
	}
	require.Error(t, CreateReplayPolicy(path, configuration, destinations))
}

func TestReplayPolicyRefreshAddsQuarantinesWithoutClaimingCleanup(t *testing.T) {
	source, err := Open(filepath.Join(t.TempDir(), "source.sqlite"))
	require.NoError(t, err)
	defer source.Close()
	_, _ = source.Trigger("http://old.fixture.test/", "fixture", "crawl", "run", 0)
	path := filepath.Join(t.TempDir(), "replay.sqlite")
	require.NoError(t, CreateReplayPolicy(path, source.Configuration(), source.RecoveryPolicy()))
	replay, err := Open(path)
	require.NoError(t, err)
	defer replay.Close()
	_, _ = source.Trigger("http://new.fixture.test/", "fixture", "crawl", "run", 0)
	newer := source.RecoveryPolicy()
	require.NoError(t, replay.RefreshReplayDestinations(newer))
	require.ErrorIs(t, replay.Check("http://new.fixture.test/path"), ErrBlocked)
	require.ErrorIs(t, replay.Check("http://old.fixture.test/path"), ErrBlocked)
	require.Equal(t, newer.Digest, replay.RecoveryPolicy().Digest)
	require.Equal(t, "waiting_for_recovery", replay.Incidents()[0].State)
	require.Error(t, source.RefreshReplayDestinations(newer))
}
