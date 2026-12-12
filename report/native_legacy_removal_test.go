package report

import (
	"context"
	"crypto/sha256"
	"github.com/iakinsey/delver/protection"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestNativeRemovalPreservesLegacyReceiptReferences(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Discover(ctx, []URL{{URI: "http://blocked.test/", Origin: "http://allowed.test/"}, {URI: "http://allowed.test/"}}))
	require.NoError(t, s.Response(ctx, "http://blocked.test/", 200))
	snapshot, err := s.OpenURLReceiptSnapshot(ctx)
	require.NoError(t, err)
	rows, done, err := snapshot.Next(ctx, 128)
	require.NoError(t, err)
	require.True(t, done)
	h := sha256.New()
	for _, row := range rows {
		HashURLReceipt(h, row)
	}
	var digest [32]byte
	copy(digest[:], h.Sum(nil))
	require.NoError(t, snapshot.Close())
	require.NoError(t, s.ActivateNativeURLAccounting(ctx, digest, 2, 1))
	host, identity, err := s.URLAccountingHostIdentity(ctx, "blocked.test")
	require.NoError(t, err)
	_, err = s.ApplyReportSource(ctx, "native/removals", 0, 1, []SourceReport{{Sequence: 1, AccountURLs: true, URLRemovals: []URLRemoval{{Host: host, HostDigest: identity, Known: 1, Visited: 1}}}})
	require.NoError(t, err, "retained legacy URL rows must not prevent native cleanup acknowledgments")
	counts, err := s.Counts(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, counts.Known)
	require.Zero(t, counts.Visited)
	// Ordinary protection cleanup can subsequently remove legacy copies without
	// subtracting the native counter transition twice.
	require.NoError(t, s.PurgeSite(ctx, "blocked.test"))
	counts, err = s.Counts(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, counts.Known)
	require.EqualValues(t, 1, counts.Hosts)
}

func TestNativeRemovalKeepsUncapturedIncomingGraph(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	source := SourceReport{Sequence: 1, AccountURLs: true, Edges: []URL{{URI: "http://blocked.test/", Origin: "http://referrer.test/"}, {URI: "http://referrer.test/"}}, Visited: []string{"http://blocked.test/"}, URLChanges: []URLTransition{{Index: 0, Known: true, Visited: true}, {Index: 1, Known: true}}}
	_, err = s.ApplyReportSource(ctx, "native/one", 0, 1, []SourceReport{source})
	require.NoError(t, err)
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer p.Close()
	s.SetProtection(p)
	incident, err := p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 1)
	require.ErrorIs(t, err, protection.ErrBlocked)
	host, identity, err := s.URLAccountingHostIdentity(ctx, "blocked.test")
	require.NoError(t, err)
	_, err = s.ApplyReportSource(ctx, "native/one", 1, 2, []SourceReport{{Sequence: 2, AccountURLs: true, URLRemovals: []URLRemoval{{Host: host, HostDigest: identity, Known: 1, Visited: 1}}}})
	require.NoError(t, err)
	targets, _, _, err := s.IncomingSites(ctx, "http://blocked.test/", 1)
	require.NoError(t, err)
	require.Len(t, targets, 2)
	require.True(t, p.PendingPropagationFor("blocked.test"))
	require.False(t, p.PendingPropagationFor("unrelated.test"))
	incident.Progress = map[string]string{"targets": "captured"}
	require.NoError(t, p.SetIncident(incident))
	require.False(t, p.PendingPropagationFor("blocked.test"))
	require.NoError(t, s.PurgeSite(ctx, "blocked.test"))
	counts, err := s.Counts(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, counts.Known)
	require.Zero(t, counts.Visited)
	require.Zero(t, counts.Edges)
}
