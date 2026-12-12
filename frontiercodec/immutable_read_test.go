package frontiercodec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestFamilyPreparationPinsHeaderInsteadOfEveryImmutablePart(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest(kind, strings.Repeat("a", 64), 1, 32<<20)
			m.DetectorFormat = 2
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if err = l.EnableConcurrentEvidence(); err != nil {
				t.Fatal(err)
			}
			key := "repeated/family/synthetic"
			raw := []byte(`{"id":"synthetic","evidence":[{"value":1},{"value":2},{"value":3}]}`)
			var digest string
			if err = l.WithOwner(m.Owners[0], func(e Engine) error {
				var err error
				digest, err = (FamilyParts{e}).Apply(ctx, key, raw, "", "initial")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			p := l.prepareEvidence(m.Owners[0])
			tx := p.transaction(ctx, "read", "epoch")
			var result map[string]interface{}
			if err = tx.Read(key, &result); err != nil {
				p.Close()
				t.Fatal(err)
			}
			op, err := p.plan("read", nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(op.Reads) != 1 || string(op.Reads[0].Key) != familyPrefix(key)+"head" {
				t.Fatalf("expected one header dependency, got %d", len(op.Reads))
			}
			if err = l.validateEvidenceReads(ctx, op); err != nil {
				t.Fatal(err)
			}
			if err = l.WithOwner(m.Owners[0], func(e Engine) error {
				_, err := (FamilyParts{e}).Apply(ctx, key, []byte(`{"id":"synthetic","evidence":[{"value":4}]}`), digest, "changed")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err = l.validateEvidenceReads(ctx, op); !errors.Is(err, ErrReadChanged) {
				t.Fatal("changed family accepted", err)
			}
			// A part without a pinned header retains the ordinary read fence.
			p = l.prepareEvidence(m.Owners[0])
			if err = p.registerFamily(key); err != nil {
				t.Fatal(err)
			}
			part := []byte(familyPrefix(key) + "part/" + familyHash([]byte(`"synthetic"`)))
			if _, err = p.Get(ctx, part); err != nil {
				p.Close()
				t.Fatal(err)
			}
			if len(p.reads) != 1 {
				p.Close()
				t.Fatal("unguarded part lost its read fence")
			}
			p.Close()
			// Even a pinned generation never hides corrupt part content.
			if err = l.WithOwner(m.Owners[0], func(e Engine) error {
				return e.Commit(ctx, []Mutation{{Record: Record{part, []byte(`"corrupt"`)}}})
			}); err != nil {
				t.Fatal(err)
			}
			p = l.prepareEvidence(m.Owners[0])
			tx = p.transaction(ctx, "corrupt", "epoch")
			err = tx.Read(key, &result)
			p.Close()
			if err == nil || !strings.Contains(err.Error(), "checksum") {
				t.Fatal("corruption accepted", err)
			}
		})
	}
}
