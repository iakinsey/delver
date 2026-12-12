package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/trap"
)

func TestTypedTrapPartsPreserveGenericReadsAndLegacyEvidence(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			e, err := openEngine(kind, filepath.Join(t.TempDir(), "db"), 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			ctx := context.Background()
			s := FamilyParts{e}
			f := trap.Family{ID: "family", Signature: []uint64{0, ^uint64(0), 1 << 62}, URLs: []uint64{}, Patterns: nil, SitePatterns: map[string][]uint64{"empty": {}, "nil": nil, "max": {^uint64(0)}}, Destinations: []string{}, Observations: []trap.Measurement{{Site: "site.example", URI: "https://site.example/", Novelty: .25, Links: 7}}}
			legacy, _ := json.Marshal(f)
			digest, err := s.Apply(ctx, "family", legacy, "", "legacy")
			if err != nil {
				t.Fatal(err)
			}
			loaded, _, err := s.LoadTrap(ctx, "family")
			if err != nil || !reflect.DeepEqual(f, loaded) {
				t.Fatal("legacy evidence changed", loaded, err)
			}
			digest, err = s.ApplyTrap(ctx, "family", f, digest, "typed")
			if err != nil {
				t.Fatal(err)
			}
			loaded, _, err = s.LoadTrap(ctx, "family")
			if err != nil || !reflect.DeepEqual(f, loaded) {
				t.Fatal("typed fingerprints/windows changed", loaded, err)
			}
			raw, _, err := s.Load(ctx, "family")
			if err != nil || !equalFamilyJSON(legacy, raw) {
				t.Fatal("generic export changed", err)
			}
			selected, _, err := s.LoadFields(ctx, "family", "id", "signature")
			var header struct {
				ID        string
				Signature []uint64
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(selected, &header); err != nil || header.ID != f.ID || !reflect.DeepEqual(header.Signature, f.Signature) {
				t.Fatal("structural lookup header changed", header, err)
			}
			f.Observations[0].Novelty = .5
			if _, err = s.ApplyTrap(ctx, "family", f, digest, "update"); err != nil {
				t.Fatal(err)
			}
			if n, err := s.Collect(ctx, "family"); err != nil || n != 0 {
				t.Fatal("ordinary update created GC debt", n, err)
			}
			actual, _, err := s.LoadTrap(ctx, "family")
			if err != nil || !reflect.DeepEqual(f, actual) {
				t.Fatal("updated evidence changed", actual, err)
			}
		})
	}
}

func TestTypedTrapWindowMatchesProductionAnalysisAcrossRestart(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			e, err := openEngine(kind, path, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { e.Close() }()
			ctx := context.Background()
			settings := trap.Default()
			expected := trap.Family{ID: "family", Signature: make([]uint64, 64)}
			for i := range expected.Signature {
				expected.Signature[i] = uint64(i + 1)
			}
			digest, err := (FamilyParts{e}).ApplyTrap(ctx, "family", expected, "", "initial")
			if err != nil {
				t.Fatal(err)
			}
			var last trap.FamilyAdvance
			for step := 0; step < 60; step++ {
				if step == 30 {
					if err = e.Close(); err != nil {
						t.Fatal(err)
					}
					e, err = openEngine(kind, path, 16<<20)
					if err != nil {
						t.Fatal(err)
					}
				}
				parts := FamilyParts{e}
				loaded, _, err := parts.LoadTrap(ctx, "family")
				if err != nil {
					t.Fatal(err)
				}
				site := fmt.Sprintf("site-%d.example", step%3)
				o := trap.Observation{Site: site, URI: fmt.Sprintf("https://%s/page/%d", site, step), Signature: expected.Signature, Tokens: 100, Links: 20, CrossSiteLinks: 1, Patterns: []uint64{1, 2, 3}, Destinations: []string{"destination.example"}}
				for i := 0; i < 20; i++ {
					o.Targets = append(o.Targets, uint64(step*20+i))
				}
				baseline := trap.AdvanceFamily(expected, o, &settings)
				actual := trap.AdvanceFamily(loaded, o, &settings)
				if !reflect.DeepEqual(baseline, actual) {
					t.Fatalf("measurements/eligibility diverged at observation %d", step)
				}
				digest, err = parts.ApplyTrap(ctx, "family", actual.Family, digest, fmt.Sprintf("event-%d", step))
				if err != nil {
					t.Fatal(err)
				}
				expected = baseline.Family
				last = actual
			}
			if len(last.Eligible) != 3 {
				t.Fatal("fixture failed to exercise production exclusion eligibility", last.Eligible)
			}
		})
	}
}
