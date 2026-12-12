package frontiercodec

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
)

func TestMissingTrapReconciliationIsIdempotentAndFencedAfterActivation(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("f", 64), 2, 32<<20)
	root := filepath.Join(t.TempDir(), "db")
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { l.Close() }()
	family := trap.Family{ID: "retained", Observations: []trap.Measurement{{Site: "safe.test", URI: "https://safe.test/"}}, SitePatterns: map[string][]uint64{"safe.test": {1, ^uint64(0)}}}
	raw, _ := json.Marshal(family)
	row := frontier.ReplayDetectorRecord{Key: "trap/family/retained", Value: raw}
	policy := checkedPolicy(t)
	if changed, err := l.RepairMissingTrapFamily(ctx, m.SourceSHA256, row, policy); err != nil || !changed {
		t.Fatal("missing family not repaired", changed, err)
	}
	if changed, err := l.RepairMissingTrapFamily(ctx, m.SourceSHA256, row, policy); err != nil || changed {
		t.Fatal("reconciliation replay rewrote live family", changed, err)
	}
	if _, err = l.RepairMissingTrapFamily(ctx, strings.Repeat("0", 64), row, policy); err == nil {
		t.Fatal("wrong capture accepted")
	}
	if err = l.Commit(ctx, m.Owners[1], []Mutation{{Record: Record{[]byte("native/detector-activated"), []byte("2")}}}); err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.RepairMissingTrapFamily(ctx, m.SourceSHA256, row, policy); err == nil {
		t.Fatal("live native evidence could be overwritten after reopen")
	}
}
