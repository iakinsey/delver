package frontiercodec

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"testing"
)

func TestIDRangesSurviveMoveAndRestartWithoutOverlap(t *testing.T) {
	m, _ := NewManifest("sqlite", fmt.Sprintf("%x", sha256.Sum256(nil)), 2, 64<<20)
	root := filepath.Join(t.TempDir(), "lab")
	lab, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	ctx := context.Background()
	owner := m.Owners[0]
	a, err := lab.ReserveIDs(ctx, owner, 0)
	if err != nil {
		t.Fatal(err)
	}
	next, _, err := lab.MoveShard(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	b, err := lab.ReserveIDs(ctx, next, 0)
	if err != nil {
		t.Fatal(err)
	}
	c, err := lab.ReserveIDs(ctx, m.Owners[1], 1)
	if err != nil {
		t.Fatal(err)
	}
	if a.Next < NewIDBase || a.End > b.Next || a.Next < c.End && c.Next < a.End || b.Next < c.End && c.Next < b.End {
		t.Fatal("overlapping ranges", a, b, c)
	}
	if _, err = lab.ReserveIDs(ctx, owner, 0); err != ErrStaleOwner {
		t.Fatal("stale allocation", err)
	}
	if err = lab.Close(); err != nil {
		t.Fatal(err)
	}
	lab, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	d, err := lab.ReserveIDs(ctx, next, 0)
	if err != nil || d.Next < b.End {
		t.Fatal("reused durable range", d, err)
	}
}

func TestImportedNativeAndPostDowngradeIDsRemainOpaqueAndUnchanged(t *testing.T) {
	m, err := NewManifest("pebble", fmt.Sprintf("%x", sha256.Sum256(nil)), 4, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	ceiling := NewIDBase + 10_000_000
	if err = m.SetImportedIDCeiling(ceiling); err != nil {
		t.Fatal(err)
	}
	lab, err := Create(filepath.Join(t.TempDir(), "lab"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	ctx := context.Background()
	old := []IdentityRef{{ID: int64(ceiling - 1), URI: "https://old-native.test/", Origin: "https://old-native.test", Site: "old-native.test"}, {ID: int64(ceiling), URI: "https://post-downgrade.test/", Origin: "https://post-downgrade.test", Site: "post-downgrade.test"}}
	got, err := lab.InternReferences(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		if got[i] != old[i] {
			t.Fatal("import changed an existing identity", got[i], old[i])
		}
	}
	fresh, err := lab.InternReferences(ctx, []IdentityRef{{URI: "https://new-generation.test/", Origin: "https://new-generation.test", Site: "new-generation.test"}})
	if err != nil || uint64(fresh[0].ID) <= ceiling {
		t.Fatal("new generation reused an imported ID", fresh, err)
	}
}
