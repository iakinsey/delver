package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
)

func TestHostRoutingBuildResumesAndFencesOldNativeFormat(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "db")
	m, _ := NewManifest("pebble", strings.Repeat("6", 64), 1, 16<<20)
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	settings := repetition.Default()
	analyzer := frontier.EvidenceAnalyzer{Repeated: settings, Epoch: "epoch"}
	policy := checkedPolicy(t)
	for i := 0; i < 150; i++ {
		site := fmt.Sprintf("site-%d.test", i)
		state := repetition.SiteState{Host: repetition.Host{Epoch: "epoch"}, Window: []repetition.Observation{{URI: "https://" + site + "/", Family: "family", Eligible: true}}}
		raw, _ := json.Marshal(state)
		if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte("repeated/site/" + site), raw}}}); err != nil {
			t.Fatal(err)
		}
	}
	original := l.shards[0].engine
	l.shards[0].engine = &checkedCommitFault{Engine: original, failAt: 2}
	if err = l.RebuildHostRouting(ctx, analyzer, policy, nil); err == nil || !strings.Contains(err.Error(), "synthetic checked commit fault") {
		t.Fatal("migration fault not exposed", err)
	}
	if l.manifest.DetectorFormat != 0 {
		t.Fatal("incomplete routing projection activated")
	}
	l.shards[0].engine = original
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	count := int64(0)
	if err = l.RebuildHostRouting(ctx, analyzer, policy, func(n int64) { count = n }); err != nil {
		t.Fatal(err)
	}
	if count != 150 || l.manifest.DetectorFormat != 2 {
		t.Fatal("resume count or activation wrong", count)
	}
	legacy := l.manifest
	legacy.DetectorFormat = 3
	if err = legacy.Validate(); err == nil {
		t.Fatal("unsupported format accepted")
	}
	prep := l.prepareEvidence(m.Owners[0])
	defer prep.Close()
	tx := newEvidenceTransaction(ctx, prep, "read")
	family, epoch, available, err := tx.ReadRepeatedHostRouting("site-149.test", "site-149.test")
	if err != nil || !available || family != "family" || epoch != "epoch" {
		t.Fatal("routing projection missing", family, epoch, available, err)
	}
	family, _, available, err = tx.ReadRepeatedHostRouting("site-149.test", "unseen.site-149.test")
	if err != nil || !available || family != "" {
		t.Fatal("unobserved subdomain inherited membership", err)
	}
	if _, err = NewWorkerStore(ctx, l, frontier.StoreParams{}, policy, nil); err == nil {
		t.Fatal("legacy adapter opened native detector format")
	}
	// Later setting changes require another deliberate rebuild, never silent
	// reuse of a partially migrated projection under a new compatibility hash.
	analyzer.Epoch = "changed"
	if err = l.RebuildHostRouting(ctx, analyzer, policy, nil); err == nil {
		t.Fatal("changed build settings reused old cursor")
	}
	if err = ctx.Err(); !errors.Is(err, nil) {
		t.Fatal(err)
	}
}
