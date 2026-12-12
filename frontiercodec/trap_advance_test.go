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

func TestPreparedTrapAdvancePreservesFullEvidenceAndMeasurements(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%v", kind, legacy), func(t *testing.T) {
				e, err := openEngine(kind, filepath.Join(t.TempDir(), "db"), 16<<20)
				if err != nil {
					t.Fatal(err)
				}
				defer e.Close()
				ctx := context.Background()
				s := FamilyParts{e}
				settings := trap.Default()
				settings.FamilyWindow = 12
				settings.SiteWindow = 4
				settings.MinimumSamples = 2
				expected := trap.Family{ID: "family", Signature: []uint64{1, 2, 3}, SitePatterns: map[string][]uint64{"empty": {}, "nil": nil}}
				if legacy {
					raw, _ := json.Marshal(expected)
					_, err = s.Apply(ctx, "family", raw, "", "initial")
				} else {
					_, err = s.ApplyTrap(ctx, "family", expected, "", "initial")
				}
				if err != nil {
					t.Fatal(err)
				}
				for step := 0; step < 40; step++ {
					site := fmt.Sprintf("site-%d.example", step%7)
					o := trap.Observation{Site: site, URI: fmt.Sprintf("https://%s/%d", site, step), Patterns: []uint64{1, uint64(step + 2)}, Targets: []uint64{uint64(step + 1)}, Destinations: []string{"outside.example"}, Links: 20, CrossSiteLinks: 1}
					want := trap.AdvanceFamily(expected, o, &settings)
					prepared, err := s.PrepareTrapAdvance(ctx, "family", o, settings)
					if err != nil {
						t.Fatal(err)
					}
					if prepared.FreshLinks != want.FreshLinks || prepared.Redundancy != want.Redundancy || prepared.Novelty != want.Novelty || !reflect.DeepEqual(prepared.Qualified, want.Qualified) || !reflect.DeepEqual(prepared.Eligible, want.Eligible) {
						t.Fatalf("measurements changed at %d", step)
					}
					op := fmt.Sprintf("event-%d", step)
					if _, err = s.CommitTrapAdvance(ctx, "family", op, prepared); err != nil {
						t.Fatal(err)
					}
					if _, err = s.CommitTrapAdvance(ctx, "family", op, prepared); err != nil {
						t.Fatal("replay", err)
					}
					actual, _, err := s.LoadTrap(ctx, "family")
					if err != nil || !reflect.DeepEqual(actual, want.Family) {
						t.Fatalf("full evidence changed at %d: %v", step, err)
					}
					expected = want.Family
				}
			})
		}
	}
}

func TestPreparedTrapAdvanceDoesNotReadOtherSitesVectors(t *testing.T) {
	e, err := openEngine("pebble", filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()
	counted := &familyPointReads{Engine: e}
	s := FamilyParts{counted}
	f := trap.Family{ID: "family", SitePatterns: map[string][]uint64{}}
	for i := 0; i < 80; i++ {
		name := fmt.Sprintf("site-%d.example", i)
		f.SitePatterns[name] = []uint64{uint64(i), 1, 2}
		f.Observations = append(f.Observations, trap.Measurement{Site: name})
	}
	if _, err = s.ApplyTrap(ctx, "family", f, "", "initial"); err != nil {
		t.Fatal(err)
	}
	counted.parts = 0
	if _, _, err = s.LoadTrap(ctx, "family"); err != nil {
		t.Fatal(err)
	}
	fullReads := counted.parts
	counted.parts = 0
	p, err := s.PrepareTrapAdvance(ctx, "family", trap.Observation{Site: "site-1.example", URI: "https://site-1.example/new", Patterns: []uint64{3}}, trap.Default())
	if err != nil {
		t.Fatal(err)
	}
	if counted.parts > fullReads-79 {
		t.Fatalf("unrelated vectors read: full=%d selected=%d", fullReads, counted.parts)
	}
	if _, err = s.CommitTrapAdvance(ctx, "other", "wrong-owner", p); err == nil {
		t.Fatal("accepted another family")
	}
	if _, err = s.CommitTrapAdvance(ctx, "family", "advance", p); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitTrapAdvance(ctx, "family", "stale-operation", p); err == nil {
		t.Fatal("accepted stale predecessor")
	}
}
