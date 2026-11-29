package recovery

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func testPolicy(t *testing.T) protection.RecoveryPolicy {
	p, e := protection.Open(filepath.Join(t.TempDir(), "p.sqlite"))
	require.NoError(t, e)
	defer p.Close()
	_, e = p.Trigger("http://blocked.test/", "synthetic", "", "", 0)
	require.ErrorIs(t, e, protection.ErrBlocked)
	return p.RecoveryPolicy()
}
func TestSanitizeJSONLCopyAndIdempotentProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{\"uri\":\"http://blocked.test/\"}\n{\"uri\":\"http://good.test/\",\"integer\":18446744073709551615}\n"), 0600))
	policy := testPolicy(t)
	proof, e := Sanitize(context.Background(), path, "jsonl", policy, nil)
	require.NoError(t, e)
	require.Zero(t, proof.Unknown)
	raw, e := os.ReadFile(path)
	require.NoError(t, e)
	require.NotContains(t, string(raw), "blocked.test")
	require.Contains(t, string(raw), "18446744073709551615")
	again, e := Sanitize(context.Background(), path, "jsonl", policy, nil)
	require.NoError(t, e)
	require.Equal(t, proof.Before, again.Before)
	require.Equal(t, proof.After, again.After)
}
func TestCompressedReportCopyAndUnknownArchiveStayExplicit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.sqlite")
	s, e := report.Open(path, false)
	require.NoError(t, e)
	require.NoError(t, s.Response(context.Background(), "http://blocked.test/", 200))
	require.NoError(t, s.Response(context.Background(), "http://good.test/", 200))
	require.NoError(t, s.Close())
	gzPath := path + ".gz"
	out, e := os.Create(gzPath)
	require.NoError(t, e)
	z := gzip.NewWriter(out)
	in, e := os.Open(path)
	require.NoError(t, e)
	_, e = io.Copy(z, in)
	require.NoError(t, e)
	in.Close()
	require.NoError(t, z.Close())
	require.NoError(t, out.Close())
	proof, e := Sanitize(context.Background(), gzPath, "sqlite-gzip", testPolicy(t), nil)
	require.NoError(t, e)
	require.Zero(t, proof.Unknown)
	archive := filepath.Join(t.TempDir(), "unknown.tar")
	f, e := os.Create(archive)
	require.NoError(t, e)
	tw := tar.NewWriter(f)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "unrecognized.bin", Mode: 0600, Size: 4}))
	_, e = tw.Write([]byte("data"))
	require.NoError(t, e)
	tw.Close()
	f.Close()
	before, e := Fingerprint(archive)
	require.NoError(t, e)
	proof, e = Sanitize(context.Background(), archive, "tar", testPolicy(t), nil)
	require.Error(t, e)
	require.NotZero(t, proof.Unknown)
	after, e := Fingerprint(archive)
	require.NoError(t, e)
	require.Equal(t, before, after)
}
func TestUnsafeArchiveAndLinksRejected(t *testing.T) {
	for _, head := range []*tar.Header{{Name: "../escape.json", Typeflag: tar.TypeReg, Size: 2}, {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}} {
		archive := filepath.Join(t.TempDir(), "bad.tar")
		f, e := os.Create(archive)
		require.NoError(t, e)
		tw := tar.NewWriter(f)
		require.NoError(t, tw.WriteHeader(head))
		if head.Size > 0 {
			_, e = tw.Write([]byte("{}"))
			require.NoError(t, e)
		}
		tw.Close()
		f.Close()
		_, e = Sanitize(context.Background(), archive, "tar", testPolicy(t), nil)
		require.Error(t, e)
	}
}
func TestFrontierCopyCompactionPreservesUnrelatedState(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "frontier")
	params := frontier.StoreParams{Path: path, Retention: frontier.DefaultRetention()}
	s, e := frontier.OpenStore(params)
	require.NoError(t, e)
	require.NoError(t, s.Admit(context.Background(), request("http://blocked.test/")))
	require.NoError(t, s.Admit(context.Background(), request("http://good.test/")))
	require.NoError(t, s.Admit(context.Background(), request("http://good.test/?target=http://blocked.test/")))
	require.NoError(t, s.Close())
	proof, e := Sanitize(context.Background(), path, "frontier", testPolicy(t), &params)
	require.NoError(t, e)
	require.Zero(t, proof.Unknown)
	s, e = frontier.OpenStore(params)
	require.NoError(t, e)
	defer s.Close()
	require.NoError(t, s.VerifyNoMatches(context.Background(), protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches))
	pending, _, e := s.Pending(context.Background(), "", 100)
	require.NoError(t, e)
	var uris []string
	for _, candidate := range pending {
		uris = append(uris, candidate.Request.URI)
	}
	require.ElementsMatch(t, []string{"http://good.test/", "http://good.test/?target=http://blocked.test/"}, uris)
}
func TestJournalRecoversInstalledCopy(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "backup.jsonl")
	old := []byte("{\"uri\":\"http://blocked.test/\"}\n")
	clean := []byte("{\"uri\":\"http://good.test/\"}\n")
	require.NoError(t, os.WriteFile(path, old, 0600))
	before, e := Fingerprint(path)
	require.NoError(t, e)
	scratch, e := os.MkdirTemp(root, ".delver-recovery-")
	require.NoError(t, e)
	replacement := filepath.Join(scratch, "replacement")
	require.NoError(t, os.WriteFile(replacement, clean, 0600))
	after, e := Fingerprint(replacement)
	require.NoError(t, e)
	policy := testPolicy(t)
	result := Result{RecoveryProof: protection.RecoveryProof{Before: before, After: after, Policy: policy.Digest, Unknown: 1}, Path: path, Format: "jsonl"}
	require.NoError(t, writeJSON(path+".protection-cleanup.json", copyJournal{path, replacement, path + ".protection-obsolete", result}))
	require.NoError(t, os.Rename(path, path+".protection-obsolete"))
	proof, e := Sanitize(context.Background(), path, "jsonl", policy, nil)
	require.NoError(t, e)
	require.Zero(t, proof.Unknown)
	raw, e := os.ReadFile(path)
	require.NoError(t, e)
	require.True(t, bytes.Equal(clean, raw))
	_, e = os.Stat(path + ".protection-obsolete")
	require.True(t, os.IsNotExist(e))
	encoded, e := json.Marshal(proof)
	require.NoError(t, e)
	require.NotContains(t, string(encoded), "blocked.test")
}

func request(uri string) message.FetcherRequest { return message.FetcherRequest{URI: uri} }

func TestRecoveryCancellationAndSpecialFilesFailWithoutMutation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copy.jsonl")
	raw := []byte("{\"uri\":\"http://allowed.test/\"}\n")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, e := FingerprintContext(ctx, path)
	require.ErrorIs(t, e, context.Canceled)
	_, e = Sanitize(ctx, path, "jsonl", testPolicy(t), nil)
	require.ErrorIs(t, e, context.Canceled)
	after, e := os.ReadFile(path)
	require.NoError(t, e)
	require.Equal(t, raw, after)
	_, e = Fingerprint("/dev/null")
	require.Error(t, e)
}
