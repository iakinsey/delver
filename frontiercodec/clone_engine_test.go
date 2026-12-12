package frontiercodec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOfflineEngineClonePreservesEveryOwnerAndOpaqueValue(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("a", 64), 4, 64<<20)
	root := t.TempDir()
	source, err := Create(filepath.Join(root, "source"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	for _, owner := range m.Owners {
		var rows []Mutation
		for i := 0; i < 4096; i++ {
			rows = append(rows, Mutation{Record: Record{Key: []byte(fmt.Sprintf("opaque/%08d", i)), Value: []byte(fmt.Sprintf(`{"id":9007199254740993,"owner":%d,"generation":%d}`, owner.Shard, i))}})
		}
		for start := 0; start < len(rows); start += 128 {
			if err = source.Commit(ctx, owner, rows[start:min(start+128, len(rows))]); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, engine := range []string{"badger", "sqlite"} {
		t.Run(engine, func(t *testing.T) {
			output := filepath.Join(root, engine)
			proofs, err := source.CloneEngine(ctx, output, engine)
			if err != nil {
				t.Fatal(err)
			}
			if len(proofs) != 4 {
				t.Fatal("missing owner proofs", proofs)
			}
			clone, err := Open(output)
			if err != nil {
				t.Fatal(err)
			}
			defer clone.Close()
			for i, owner := range m.Owners {
				if proofs[i].Records != 4096 {
					t.Fatal("missing records", proofs[i])
				}
				err = clone.WithOwner(owner, func(e Engine) error {
					check, err := Walk(ctx, e, nil)
					if err == nil && check != proofs[i] {
						t.Fatal("reopen changed logical state", check, proofs[i])
					}
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err = source.CloneEngine(ctx, output, engine); err == nil {
				t.Fatal("overwrote existing clone")
			}
		})
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	output := filepath.Join(root, "cancelled")
	if _, err = source.CloneEngine(ctx, output, "badger"); err == nil {
		t.Fatal("cancelled clone succeeded")
	}
	if _, err = os.Stat(output); !os.IsNotExist(err) {
		t.Fatal("published cancelled clone", err)
	}
}
