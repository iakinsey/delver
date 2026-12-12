package capture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixtureFile(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
}
func TestProtectedProjectionAndRepartition(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	digest := strings.Repeat("a", 64)
	spec := Spec{Owners: filepath.Join(root, "owners"), Records: filepath.Join(root, "records"), Shards: 2, RememberHistory: true}
	spec.OwnersSHA256 = fixtureFile(t, spec.Owners, "{\"Row\":{\"id\":1},\"State\":\"pending\"}\n")
	spec.RecordsSHA256 = fixtureFile(t, spec.Records, "{\"id\":1,\"uri\":\"https://a.test/1\",\"origin\":\"https://a.test\",\"site\":\"a.test\",\"payload\":{\"request\":{\"depth\":2,\"hops\":1}}}\n{\"id\":2,\"uri\":\"https://b.test/old\",\"origin\":\"https://b.test\",\"site\":\"b.test\"}\n")
	path := filepath.Join(root, "fixture.gz")
	counts, err := WriteProjection(ctx, path, spec, digest)
	if err != nil || counts.Active != 1 || counts.Scanned != 2 {
		t.Fatal(counts, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	for _, n := range []int{1, 2, 4, 8} {
		spec.Shards = n
		cores, restored, err := LoadProjection(ctx, path, hash, spec, digest)
		if err != nil || restored != counts {
			t.Fatal(restored, err)
		}
		pending, known := 0, 0
		for _, c := range cores {
			pending += c.Len()
			warm := c.WarmSnapshot()
			for _, h := range warm.Seen {
				known += len(h)
			}
		}
		if pending != 1 || known != 2 {
			t.Fatal(pending, known)
		}
	}
	if _, _, err := LoadProjection(ctx, path, hash, spec, strings.Repeat("b", 64)); err == nil {
		t.Fatal("stale protection accepted")
	}
	if _, _, err := LoadProjection(ctx, path, strings.Repeat("0", 64), spec, digest); err == nil {
		t.Fatal("wrong file hash accepted")
	}
	spec.RecordsSHA256 = strings.Repeat("c", 64)
	if _, _, err := LoadProjection(ctx, path, hash, spec, digest); err == nil {
		t.Fatal("different capture accepted")
	}
}

func TestProjectionReprotectionDropsTargetsAndPreservesUnrelatedWork(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer policy.Close()
	oldDigest := policy.RecoveryPolicy().Digest
	spec := Spec{Owners: filepath.Join(root, "owners"), Records: filepath.Join(root, "records"), Shards: 2, RememberHistory: true}
	spec.OwnersSHA256 = fixtureFile(t, spec.Owners, "{\"Row\":{\"id\":1},\"State\":\"pending\"}\n{\"Row\":{\"id\":2},\"State\":\"pending\"}\n")
	spec.RecordsSHA256 = fixtureFile(t, spec.Records, "{\"id\":1,\"uri\":\"http://drop.test/a\",\"origin\":\"http://drop.test\",\"site\":\"drop.test\"}\n{\"id\":2,\"uri\":\"http://keep.test/a\",\"origin\":\"http://keep.test\",\"site\":\"keep.test\",\"payload\":{\"request\":{\"depth\":3,\"hops\":2,\"origin\":\"http://drop.test/ref\"}}}\n")
	original := filepath.Join(root, "original.gz")
	if _, e = WriteProjection(ctx, original, spec, oldDigest); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(original)
	if e != nil {
		t.Fatal(e)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	if _, e = policy.Trigger("http://drop.test/", "synthetic", "crawl", "run", 0); e != protection.ErrBlocked {
		t.Fatal(e)
	}
	output := filepath.Join(root, "new.gz")
	counts, proof, e := ReprotectProjection(ctx, original, hash, output, spec, oldDigest, policy)
	if e != nil || counts.Active != 1 || proof.DroppedActive != 1 || proof.RewrittenActive != 1 || proof.DroppedHistorySites != 1 {
		t.Fatal(counts, proof, e)
	}
	unchanged, e := os.ReadFile(original)
	if e != nil || !bytes.Equal(unchanged, raw) {
		t.Fatal("refresh mutated its input", e)
	}
	updated, e := os.ReadFile(output)
	if e != nil {
		t.Fatal(e)
	}
	newHash := fmt.Sprintf("%x", sha256.Sum256(updated))
	cores, _, e := LoadProjection(ctx, output, newHash, spec, policy.DestinationDigest())
	if e != nil {
		t.Fatal(e)
	}
	var work []next.Work
	for _, c := range cores {
		work = append(work, c.Snapshot()...)
	}
	if len(work) != 1 || work[0].URL != "http://keep.test/a" || work[0].Source != "" || work[0].Depth != 3 || work[0].Hops != 2 {
		t.Fatal(work)
	}
	if _, _, e = LoadProjection(ctx, output, newHash, spec, oldDigest); e == nil {
		t.Fatal("refreshed fixture accepted an obsolete policy")
	}
	if _, _, e = ReprotectProjection(ctx, original, hash, output, spec, oldDigest, policy); e == nil {
		t.Fatal("refresh overwrote an existing generation")
	}
}
