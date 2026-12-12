package report

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
)

func TestProtectedReadsRemainAvailableBeforePhysicalCleanup(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 120; n++ {
		host := "safe.test"
		if n >= 60 {
			host = "blocked.test"
		}
		c := savedFixture(fmt.Sprint(n), host, int64(n+100), 200)
		require.NoError(t, s.RecordDiscovery(ctx, fmt.Sprint(n), c, []URL{{URI: c.URI, Origin: "http://peer.test/"}}))
	}
	before, err := s.Graph(ctx, GraphOptions{Host: "peer.test", Depth: 2, NodeLimit: 100, EdgeLimit: 100})
	require.NoError(t, err)
	require.Len(t, before.Nodes, 3)
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	_, err = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.True(t, p.HasUnfinished())
	records, err := s.Records(ctx, RecordQuery{Limit: 50})
	require.NoError(t, err)
	require.Len(t, records, 51, "blocked newest rows must not hide older eligible records")
	for _, r := range records {
		require.Equal(t, "safe.test", r.Host)
	}
	hosts, err := s.Search(ctx, "", "", 100)
	require.NoError(t, err)
	for _, h := range hosts {
		require.NotEqual(t, "blocked.test", h.Name)
	}
	h, err := s.HostReport(ctx, "safe.test")
	require.NoError(t, err)
	require.EqualValues(t, 60, h.Attempts)
	graph, err := s.Graph(ctx, GraphOptions{Host: "peer.test", Depth: 2, NodeLimit: 100, EdgeLimit: 100})
	require.NoError(t, err)
	for _, node := range graph.Nodes {
		require.NotEqual(t, "blocked.test", node.Name)
	}
	var remains int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM saved_records WHERE host='blocked.test'").Scan(&remains))
	require.Equal(t, 60, remains)
}

func TestProtectedReadURLScopeAndPublicationFence(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 3; n++ {
		c := savedFixture(fmt.Sprint(n), "url-only.test", int64(n+100), 200)
		c.URI = fmt.Sprintf("http://url-only.test/%d", n)
		if n == 1 {
			c.Features["title"] = "Reference http://blocked.test/page"
		}
		require.NoError(t, s.RecordDiscovery(ctx, fmt.Sprint(n), c, []URL{{URI: c.URI}}))
	}
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	lists := []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "http://url-only.test/"}, {Value: "http://url-only.test/0"}, {Value: "blocked.test", Domain: true}}}}
	require.NoError(t, p.Update(p.Configuration().Revision, lists, p.Configuration().Rules))
	rows, err := s.Records(ctx, RecordQuery{Limit: 50})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "http://url-only.test/2", rows[0].URI)
	h, err := s.HostReport(ctx, "url-only.test")
	require.NoError(t, err)
	require.EqualValues(t, 2, h.Attempts)
	// Numeric attempts describe allowed request URLs; blocked references are
	// excluded from returned text and complete record rows.
	require.Len(t, h.Titles, 1)
	require.Equal(t, "Fixture title", h.Titles[0]["value"])
	reader, err := s.protectedReader(ctx)
	require.NoError(t, err)
	defer reader.Close()
	require.True(t, reader.visible(`{"uri":"http://later.test/"}`))
	_, err = p.Trigger("http://later.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	require.ErrorIs(t, reader.fence(), protection.ErrChanged)
}

func TestHostReportUsesOneConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	c := savedFixture("one", "single.test", 100, 200)
	require.NoError(t, s.RecordDiscovery(ctx, "one", c, []URL{{URI: c.URI}}))
	s.db.SetMaxOpenConns(1)
	result, err := s.HostReport(ctx, "single.test")
	require.NoError(t, err)
	require.Len(t, result.Records, 1)
}

func TestProtectedReadChecksReferencesInCustomRecordIdentities(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	record := RecordFromAnalysis("custom", savedFixture("custom", "allowed.test", 100, 200))
	record.Key = "custom-http://blocked.test/private"
	require.NoError(t, s.ImportRecords(ctx, []SavedRecord{record}))
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	_, err = p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	rows, err := s.Records(ctx, RecordQuery{Limit: 50})
	require.NoError(t, err)
	require.Empty(t, rows)
}
