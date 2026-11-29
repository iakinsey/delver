package protection

import (
	"context"
	"github.com/iakinsey/delver/history"
	"github.com/stretchr/testify/require"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoveryCopiesGateCompletionWithoutBlockingUnrelatedGraph(t *testing.T) {
	p := fixturePolicy(t)
	copy := RecoveryCopy{ID: "backup", Host: "fixture-host", Path: "/synthetic/project/report.sqlite.gz", Format: "sqlite-gzip", SHA256: strings.Repeat("a", 64)}
	require.NoError(t, p.RegisterRecovery(p.Configuration().Revision, copy))
	i, e := p.Trigger("http://blocked.test/", "context-fixture", "crawl", "run", 0)
	require.ErrorIs(t, e, ErrBlocked)
	i.State = "completed"
	require.NoError(t, p.SetIncident(i))
	stored, e := p.PrivateIncident(i.ID)
	require.NoError(t, e)
	require.Equal(t, "waiting_for_recovery", stored.State)
	require.False(t, p.HasUnfinished())
	require.Equal(t, 1, p.PendingRecoveryCopies())
	policy := p.RecoveryPolicy()
	require.NoError(t, policy.Validate())
	proof := RecoveryProof{Before: copy.SHA256, After: strings.Repeat("b", 64), Policy: policy.Digest, Unknown: 1}
	require.Error(t, p.VerifyRecovery(p.Configuration().Revision, copy.ID, proof))
	proof.Unknown = 0
	require.NoError(t, p.VerifyRecovery(p.Configuration().Revision, copy.ID, proof))
	stored, e = p.PrivateIncident(i.ID)
	require.NoError(t, e)
	require.Equal(t, "completed", stored.State)
	require.Zero(t, p.PendingRecoveryCopies())
	_, e = p.Trigger("http://second.test/", "context-fixture", "crawl", "run", 0)
	require.ErrorIs(t, e, ErrBlocked)
	require.Equal(t, 1, p.PendingRecoveryCopies())
	require.Error(t, p.VerifyRecovery(p.Configuration().Revision, copy.ID, proof))
}
func TestRecoveryRegistrationRevisionAndUnsupportedFormat(t *testing.T) {
	p := fixturePolicy(t)
	r := RecoveryCopy{ID: "fixture", Host: "host", Path: "/project/backup", Format: "unknown", SHA256: strings.Repeat("a", 64)}
	require.Error(t, p.RegisterRecovery(p.Configuration().Revision, r))
	r.Format = "tar"
	require.Error(t, p.RegisterRecovery(0, r))
	require.NoError(t, p.RegisterRecovery(p.Configuration().Revision, r))
	state := p.PublicSnapshot()
	state.RecoveryCopies[0].Path = "mutated"
	require.NotEqual(t, "mutated", p.Configuration().RecoveryCopies[0].Path)
}

func TestCompressedPurgeVerificationInspectsClosedSegments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{\"url\":\"https://blocked.test/a\"}\n{\"url\":\"https://allowed.test/\"}\n"), 0600))
	require.NoError(t, history.Convert(context.Background(), path, history.Options{}, nil))
	match := func(s string) bool { return strings.Contains(s, "blocked.test") }
	require.Error(t, VerifyJSONL(context.Background(), path, match))
	require.NoError(t, RewriteJSONL(context.Background(), path, match))
	require.NoError(t, VerifyJSONL(context.Background(), path, match))
	r, e := history.Open(path)
	require.NoError(t, e)
	defer r.Close()
	raw, e := io.ReadAll(r)
	require.NoError(t, e)
	require.Contains(t, string(raw), "allowed.test")
	require.NotContains(t, string(raw), "blocked.test")
}

func TestMissingActiveHistoryCannotHideCompressedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{\"uri\":\"http://blocked.test/\"}\n"), 0600))
	require.NoError(t, history.Convert(context.Background(), path, history.Options{}, nil))
	require.NoError(t, os.Remove(path))
	require.Error(t, VerifyJSONL(context.Background(), path, func(raw string) bool { return strings.Contains(raw, "blocked.test") }))
}
