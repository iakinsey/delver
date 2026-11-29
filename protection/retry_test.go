package protection

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSharedCleanupRetryIsAtomicAndKeepsOtherStates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.sqlite")
	p, e := Open(path)
	require.NoError(t, e)
	var members []Incident
	for _, host := range []string{"one.test", "two.test", "cancelled.test", "unrelated.test"} {
		i, e := p.Trigger("http://"+host+"/", "synthetic", "crawl", "run", 0)
		require.ErrorIs(t, e, ErrBlocked)
		members = append(members, i)
	}
	for n, i := range members {
		i.State, i.Error = "failed", "synthetic failure"
		i.Progress["targets"] = "captured"
		if n < 3 {
			i.Progress["cleanup_leader"] = members[0].ID
		}
		if n == 2 {
			i.State = "cancelled"
		}
		require.NoError(t, p.SetIncident(i))
	}
	require.NoError(t, p.RetryIncident(members[1].ID))
	for n, expected := range []string{"pending", "pending", "cancelled", "failed"} {
		i, e := p.PrivateIncident(members[n].ID)
		require.NoError(t, e)
		require.Equal(t, expected, i.State)
		require.Equal(t, members[n].Targets, i.Targets)
		require.ErrorIs(t, p.Check(members[n].URL), ErrBlocked, "retry must not lift enforcement")
	}
	require.Error(t, p.RetryIncident(members[1].ID))
	require.NoError(t, p.Close())
	p, e = Open(path)
	require.NoError(t, e)
	defer p.Close()
	for n, expected := range []string{"pending", "pending", "cancelled", "failed"} {
		i, e := p.PrivateIncident(members[n].ID)
		require.NoError(t, e)
		require.Equal(t, expected, i.State)
	}
}

func TestSharedCleanupRetryPersistenceFailureRestoresFailedMembers(t *testing.T) {
	p, e := Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	first, e := p.Trigger("http://one.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, ErrBlocked)
	second, e := p.Trigger("http://two.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, e, ErrBlocked)
	for _, i := range []Incident{first, second} {
		i.State, i.Error = "failed", "synthetic failure"
		i.Progress["cleanup_leader"] = first.ID
		require.NoError(t, p.SetIncident(i))
	}
	before := p.Snapshot().Incidents
	require.NoError(t, p.db.Close())
	require.Error(t, p.RetryIncident(second.ID))
	require.Equal(t, before, p.Snapshot().Incidents)
	require.Error(t, p.HealthError())
}
