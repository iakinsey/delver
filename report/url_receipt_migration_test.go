package report

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"testing"
)

func TestURLReceiptSnapshotRejectsChangedSetAtActivation(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Discover(ctx, []URL{{URI: "http://site.test/old"}}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.OpenURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	// Keep the same totals but replace the receipt after the consistent snapshot.
	if err = s.PurgeURL(ctx, "http://site.test/old"); err != nil {
		t.Fatal(err)
	}
	if err = s.Discover(ctx, []URL{{URI: "http://site.test/new"}}); err != nil {
		t.Fatal(err)
	}
	rows, done, err := snapshot.Next(ctx, 128)
	if err != nil || !done || len(rows) != 1 || rows[0].Key != sha256.Sum256([]byte("http://site.test/old")) {
		t.Fatal(rows, done, err)
	}
	h := sha256.New()
	HashURLReceipt(h, rows[0])
	var digest [32]byte
	copy(digest[:], h.Sum(nil))
	snapshot.Close()
	if err = s.ActivateNativeURLAccounting(ctx, digest, 1, 0); err == nil {
		t.Fatal("same totals concealed a changed URL set")
	}
	if err = s.Discover(ctx, []URL{{URI: "http://site.test/later"}}); err != nil {
		t.Fatal("failed cutover fenced legacy writes", err)
	}
}
func TestURLReceiptRestoreFailureKeepsAuthoritativeNativeMode(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u := SourceReport{Sequence: 1, AccountURLs: true, Edges: []URL{{URI: "http://site.test/a"}}, URLChanges: []URLTransition{{Index: 0, Known: true}}}
	if _, err = s.ApplyReportSource(ctx, "native/one", 0, 1, []SourceReport{u}); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginLegacyURLReceiptRestore(ctx, "operation"); err != nil {
		t.Fatal(err)
	}
	row := URLReceipt{Key: sha256.Sum256([]byte("http://site.test/a")), Host: "site.test"}
	if err = s.AppendLegacyURLReceiptRestore(ctx, "operation", []URLReceipt{row}); err != nil {
		t.Fatal(err)
	}
	if err = s.FinishLegacyURLReceiptRestore(ctx, "operation", [32]byte{}, 1, 0); err == nil {
		t.Fatal("bad reverse digest accepted")
	}
	if err = s.Response(ctx, "http://site.test/a", 200); err == nil {
		t.Fatal("failed reverse projection enabled legacy writes")
	}
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 0 {
		t.Fatal(counts, err)
	}
}

func TestURLReceiptActivationReplayRequiresOriginalCounts(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	digest := sha256.Sum256(nil)
	if err = s.ActivateNativeURLAccounting(ctx, digest, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err = s.ActivateNativeURLAccounting(ctx, digest, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err = s.ActivateNativeURLAccounting(ctx, digest, 1, 0); err == nil {
		t.Fatal("activation replay accepted different counts")
	}
}
