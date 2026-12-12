package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

type projectionCommitFault struct {
	inner     repetition.Writer
	failed    bool
	summaries []int
}

func (w *projectionCommitFault) RepeatedPages(updates []repetition.Update) error {
	if err := w.inner.RepeatedPages(updates); err != nil {
		return err
	}
	for _, u := range updates {
		for _, f := range u.Families {
			w.summaries = append(w.summaries, f.Sites)
		}
	}
	if !w.failed {
		w.failed = true
		return errors.New("synthetic failure after report commit")
	}
	return nil
}

func TestNativeProjectionReplaysAfterReportCommitAndHydratesSharedFamily(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	metadata, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	defer metadata.Close()
	policy := checkedPolicy(t)
	metadata.SetProtection(policy)
	m, _ := NewManifest("pebble", strings.Repeat("1", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	analyzer := metadata.EvidenceConfiguration()
	d, err := NewDetector(l, analyzer, policy)
	if err != nil {
		t.Fatal(err)
	}
	family := repetition.Family{ID: strings.Repeat("a", 64), Epoch: analyzer.Epoch, Sites: 9, SupportSites: 9, Confirmed: true, Representative: "https://safe.test/"}
	key := "repeated/family/" + family.ID
	familyOwner, _ := m.RouteFamily(key)
	raw, _ := json.Marshal(repetition.FamilyState{Family: family})
	if err = l.WithOwner(familyOwner, func(e Engine) error { _, err := (FamilyParts{e}).Apply(ctx, key, raw, "", "family-seed"); return err }); err != nil {
		t.Fatal(err)
	}
	for i, owner := range m.Owners {
		old := family
		old.Sites = i + 1
		raw, _ := json.Marshal(repetition.Update{Families: []repetition.Family{old}})
		if err = l.Commit(ctx, owner, []Mutation{{Record: Record{[]byte("native/evidence-outbox/00000000000000000001"), raw}}}); err != nil {
			t.Fatal(err)
		}
	}
	ledger, err := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	ledger.SetProtection(policy)
	writer := &projectionCommitFault{inner: ledger}
	if err = d.ProjectRepeated(ctx, metadata, writer); err == nil || !strings.Contains(err.Error(), "after report commit") {
		t.Fatal("commit fault not exposed", err)
	}
	if pending, err := d.hasRepeatedProjection(ctx); err != nil || !pending {
		t.Fatal("native outbox acknowledged failed transfer", pending, err)
	}
	// Re-create the projector as a restart would. Durable receipts, not its mutex
	// or rotation cursor, must prevent a second report revision for the same entry.
	d, err = NewDetector(l, analyzer, policy)
	if err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 8; pass++ {
		pending, err := d.hasRepeatedProjection(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !pending {
			break
		}
		if err = d.ProjectRepeated(ctx, metadata, writer); err != nil {
			t.Fatal(err)
		}
	}
	if pending, err := d.hasRepeatedProjection(ctx); err != nil || pending {
		t.Fatal("native projection did not drain", pending, err)
	}
	for _, sites := range writer.summaries {
		if sites != 9 {
			t.Fatal("stale cross-owner family count projected", sites)
		}
	}
	revision, err := ledger.RepeatedRevision(ctx)
	if err != nil || revision != 3 {
		t.Fatal("duplicate or missing global report revision", revision, err)
	}
}
