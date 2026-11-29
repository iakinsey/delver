package report

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
)

func TestAtlasFiltersActiveProtectionBeforePhysicalCleanup(t *testing.T) {
	s, path, _ := atlasFixture(t, 30)
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	_, err = p.Trigger("http://h15.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.True(t, p.HasUnfinished())
	ctx := context.Background()
	info, err := s.GenerateAtlas(ctx, path, "filtered", DefaultAtlasOptions(), func(string) {})
	require.NoError(t, err)
	require.Equal(t, p.DestinationDigest(), info.ProtectionDigest)
	require.Equal(t, 29, info.Hosts)
	require.Equal(t, 27, info.Edges)
	search, err := AtlasSearch(ctx, path, "h15.test", info.ID)
	require.NoError(t, err)
	require.Empty(t, search)
	search, err = AtlasSearch(ctx, path, "h16.test", info.ID)
	require.NoError(t, err)
	require.Len(t, search, 1)
	var remains int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM hosts WHERE name='h15.test'").Scan(&remains))
	require.Equal(t, 1, remains, "test must exercise filtering before physical deletion")
}

func TestAtlasRejectsPolicyChangesBeforePublication(t *testing.T) {
	s, path, _ := atlasFixture(t, 30)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	_, err = s.GenerateAtlas(context.Background(), path, "outdated", DefaultAtlasOptions(), func(phase string) {
		if phase == "Writing spatial index" {
			_, triggerErr := p.Trigger("http://h15.test/", "synthetic", "crawl", "run", 0)
			require.ErrorIs(t, triggerErr, protection.ErrBlocked)
		}
	})
	require.ErrorIs(t, err, protection.ErrChanged)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	matches, err := filepath.Glob(path + ".outdated.tmp*")
	require.NoError(t, err)
	require.Empty(t, matches)
}
