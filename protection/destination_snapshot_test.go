package protection

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDestinationSnapshotStableAcrossCleanupAndRuleChanges(t *testing.T) {
	p := policy(t)
	initial, before := p.DestinationHostFilter()
	require.False(t, p.HasDestinationBlocks())
	l := List{ID: "fixture", Name: "Fixture", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []Entry{{Value: "blocked.test", Domain: true}, {Value: "http://url-only.test/page"}}}
	s := p.Snapshot()
	require.NoError(t, p.Update(s.Revision, []List{l}, s.Rules))
	digest, filter := p.DestinationHostFilter()
	require.NotEqual(t, initial, digest)
	require.True(t, p.HasDestinationBlocks())
	require.True(t, filter("sub.blocked.test"))
	require.False(t, before("sub.blocked.test"), "captured index must be immutable")
	require.False(t, filter("url-only.test"), "URL entries must not become domain blocks")
	require.False(t, filter("unrelated.test"))
	i, err := p.Trigger("http://quarantined.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, ErrBlocked)
	digest, filter = p.DestinationHostFilter()
	require.True(t, filter("sub.quarantined.test"))
	i.State = "running"
	i.Progress["destination"] = "results"
	require.NoError(t, p.SetIncident(i))
	require.Equal(t, digest, p.DestinationDigest())
	s = p.Snapshot()
	require.NoError(t, p.Update(s.Revision, s.Lists, nil))
	require.Equal(t, digest, p.DestinationDigest(), "text-rule edits do not change destination filtering")
	require.NoError(t, p.GuardDestinationDigest(digest, func() error { return nil }))
	require.ErrorIs(t, p.GuardDestinationDigest(initial, func() error { t.Fatal("stale publication executed"); return nil }), ErrChanged)
}
