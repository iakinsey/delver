package frontiercodec

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/trap"
)

func TestStructuralLookupIsIndependentOfShardPlacement(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		for _, count := range []int{1, 2, 4, 8} {
			t.Run(fmt.Sprintf("%s/%d", kind, count), func(t *testing.T) {
				m, err := NewManifest(kind, strings.Repeat("a", 64), count, 64<<20)
				if err != nil {
					t.Fatal(err)
				}
				l, err := Create(filepath.Join(t.TempDir(), "db"), m)
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
				ctx := context.Background()
				a, b := make([]uint64, 64), make([]uint64, 64)
				for i := range a {
					a[i] = uint64(i + 1)
					b[i] = a[i]
				}
				b[0]++
				for i := 0; i < 100; i++ {
					id := fmt.Sprintf("z-%03d", i)
					signature := a
					if i >= 60 {
						id = fmt.Sprintf("a-%03d", i-60)
						signature = b
					}
					owner := m.RouteFamilyMustForTest(t, id)
					var mutations []Mutation
					for _, prefix := range trap.BandPrefixes("trap/band/", signature) {
						mutations = append(mutations, Mutation{Record: Record{append(prefix, []byte(id)...), []byte("true")}})
					}
					if err = l.Commit(ctx, owner, mutations); err != nil {
						t.Fatal(err)
					}
				}
				ids, err := l.StructuralCandidates(ctx, "trap/band/", a)
				if err != nil {
					t.Fatal(err)
				}
				if len(ids) != 64 {
					t.Fatalf("global candidate bound changed: %d", len(ids))
				}
				for i := 0; i < 60; i++ {
					if !ids[fmt.Sprintf("z-%03d", i)] {
						t.Fatalf("lost first-band candidate %d", i)
					}
				}
				for i := 0; i < 4; i++ {
					if !ids[fmt.Sprintf("a-%03d", i)] {
						t.Fatalf("lost second-band candidate %d", i)
					}
				}
				if ids["a-004"] {
					t.Fatal("per-shard cap changed legacy candidate set")
				}
				if empty, err := l.StructuralCandidates(ctx, "repeated/band/", a); err != nil || len(empty) != 0 {
					t.Fatal("mixed independent detection namespaces", empty, err)
				}
				if _, err = l.StructuralCandidates(ctx, "unknown/", a); err == nil {
					t.Fatal("unknown namespace accepted")
				}
			})
		}
	}
}

func (m Manifest) RouteFamilyMustForTest(t *testing.T, id string) Owner {
	t.Helper()
	owner, err := m.RouteFamily("trap/family/" + id)
	if err != nil {
		t.Fatal(err)
	}
	return owner
}
