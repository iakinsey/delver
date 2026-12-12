package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

func TestCompactTrapSanitizationPreservesEvidenceAndRetiresAllOldCopies(t *testing.T) {
	for _, kind := range []string{"json", "typed", "log"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "db")
			engine, err := openEngine("pebble", path, 8<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if engine != nil {
					engine.Close()
				}
			}()
			key := "trap/family/selected"
			signature := make([]uint64, 64)
			for i := range signature {
				signature[i] = uint64(i + 1)
			}
			family := trap.Family{ID: "selected", Signature: signature, URLs: []uint64{9007199254740993, ^uint64(0)}, Patterns: []uint64{^uint64(0), 7}, SitePatterns: map[string][]uint64{"blocked.test": {^uint64(0)}, "safe.test": {9007199254740993}}, Destinations: []string{"blocked.test", "safe.test"}, Observations: []trap.Measurement{{Site: "blocked.test", URI: "https://blocked.test/page", Links: 4}, {Site: "safe.test", URI: "https://safe.test/page", Links: 17, Novelty: .2, Redundancy: .8}}}
			storage := FamilyParts{engine}
			if kind == "log" {
				prepared, _, err := prepareTrapLogAdvance(key, familyHeader{}, family, trap.Observation{Site: "safe.test", URI: "https://safe.test/second", Signature: signature, Targets: []uint64{12}, Patterns: []uint64{7}, Destinations: []string{"safe.test"}, Links: 17}, trap.Default())
				if err != nil {
					t.Fatal(err)
				}
				if err := engine.Commit(ctx, prepared.logWrites); err != nil {
					t.Fatal(err)
				}
			} else if kind == "typed" {
				if _, err := storage.ApplyTrap(ctx, key, family, "", "seed"); err != nil {
					t.Fatal(err)
				}
			} else {
				raw, _ := json.Marshal(family)
				if _, err := storage.Apply(ctx, key, raw, "", "seed"); err != nil {
					t.Fatal(err)
				}
			}
			directory, _ := json.Marshal(key)
			if err := engine.Commit(ctx, []Mutation{{Record: Record{Key: familyDirectoryKey(key), Value: directory}}, {Record: Record{Key: []byte("repeated/site/unrelated.test"), Value: []byte(`{"uri":"https://unrelated.test/"}`)}}}); err != nil {
				t.Fatal(err)
			}
			for start := 0; start < 270; start += 100 {
				var rows []Mutation
				for i := start; i < min(start+100, 270); i++ {
					rows = append(rows, Mutation{Record: Record{Key: []byte(fmt.Sprintf("%spart/stale-%04d", familyPrefix(key), i)), Value: []byte(`{"uri":"https://blocked.test/old-copy"}`)}})
				}
				if err := engine.Commit(ctx, rows); err != nil {
					t.Fatal(err)
				}
			}
			retired, _ := json.Marshal(retiredFamilyReferences{References: []string{"https://blocked.test/retired"}, Signature: signature})
			if err := engine.Commit(ctx, []Mutation{{Record: Record{Key: familyRetiredKey(key, "retired"), Value: retired}}}); err != nil {
				t.Fatal(err)
			}
			before, digest, err := storage.LoadTrap(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
			raw, _ := json.Marshal(before)
			clean, changed, err := protection.SanitizeJSON(raw, match)
			if err != nil || !changed {
				t.Fatal("fixture was not matched", err)
			}
			var expected trap.Family
			if err := json.Unmarshal(clean, &expected); err != nil {
				t.Fatal(err)
			}
			expected.URLs = nil
			if _, err := PrepareCompactTrapSanitization(ctx, engine, key, "stale-generation", match); !errors.Is(err, ErrReadChanged) {
				t.Fatal("stale selection accepted", err)
			}
			target, err := PrepareCompactTrapSanitization(ctx, engine, key, digest, match)
			if err != nil || len(target.Mutations) == 0 || len(target.Mutations) > 128 {
				t.Fatal("sanitization preparation failed", err)
			}
			// Preparation must leave the original generation untouched.
			if _, current, err := storage.LoadTrap(ctx, key); err != nil || current != digest {
				t.Fatal("preparation mutated storage", err)
			}
			if err := engine.Commit(ctx, target.Mutations); err != nil {
				t.Fatal(err)
			}
			got, _, err := storage.LoadTrap(ctx, key)
			if err != nil || !reflect.DeepEqual(got, expected) {
				t.Fatal("sanitized family changed surviving evidence", err)
			}
			replay, err := PrepareCompactTrapSanitization(ctx, engine, key, digest, func(string) bool { return false })
			if err != nil || len(replay.Mutations) != 0 || !bytes.Equal(replay.JobKey, target.JobKey) {
				t.Fatal("pending target was reselected", err)
			}
			for passNo := 0; ; passNo++ {
				if passNo > 20 {
					t.Fatal("retirement did not finish")
				}
				pass, err := PrepareCompactFamilyRemovalPass(ctx, engine, target.JobKey)
				if err != nil || pass.Scanned > 127 || len(pass.Mutations) > 128 {
					t.Fatal("unbounded or failed retirement", err)
				}
				if err := engine.Commit(ctx, pass.Mutations); err != nil {
					t.Fatal(err)
				}
				if passNo == 0 {
					if err := engine.Close(); err != nil {
						t.Fatal(err)
					}
					engine, err = openEngine("pebble", path, 8<<20)
					if err != nil {
						t.Fatal(err)
					}
					storage = FamilyParts{engine}
				}
				if pass.Complete {
					break
				}
			}
			rows, err := engine.Scan(ctx, []byte(familyPrefix(key)), nil, 128)
			if err != nil || len(rows) != 2 {
				t.Fatal("old parts or events remained", len(rows), err)
			}
			for _, row := range rows {
				if bytes.Contains(row.Value, []byte("blocked.test")) {
					t.Fatal("retained checkpoint contains blocked metadata")
				}
			}
			if rows, err := engine.Scan(ctx, familyRetiredPrefix(key), nil, 1); err != nil || len(rows) != 0 {
				t.Fatal("retired reference remained", err)
			}
			if _, err := engine.Get(ctx, familyDirectoryKey(key)); err != nil {
				t.Fatal("surviving family lost directory", err)
			}
			if _, err := engine.Get(ctx, []byte("repeated/site/unrelated.test")); err != nil {
				t.Fatal("unrelated metadata lost", err)
			}
			_, freshDigest, err := storage.LoadTrap(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			if noOp, err := PrepareCompactTrapSanitization(ctx, engine, key, freshDigest, match); err != nil || len(noOp.Mutations) != 0 || len(noOp.JobKey) != 0 {
				t.Fatal("clean replay was not a no-op", err)
			}
			o := trap.Observation{Site: "safe.test", URI: "https://safe.test/after-cleanup", Signature: signature, Targets: []uint64{77}, Patterns: []uint64{7}, Destinations: []string{"safe.test"}, Links: 17}
			settings := trap.Default()
			wantNext := trap.AdvanceFamily(trapFamilyNext(expected, o.Site), o, &settings).Family
			prepared, err := storage.PrepareTrapAdvance(ctx, key, o, settings)
			if err != nil {
				t.Fatal("sanitized family cannot advance", err)
			}
			if _, err := storage.CommitTrapAdvance(ctx, key, "next", prepared); err != nil {
				t.Fatal(err)
			}
			if _, err := storage.CommitTrapAdvance(ctx, key, "next", prepared); err != nil {
				t.Fatal("advance replay failed", err)
			}
			got, _, err = storage.LoadTrap(ctx, key)
			if err != nil || !reflect.DeepEqual(got, wantNext) {
				t.Fatal("post-cleanup observation changed evidence", err)
			}
			// The current window may be clean while an older retained copy is
			// still matched. Retire history without changing that clean window.
			if err := engine.Commit(ctx, []Mutation{{Record: Record{Key: familyRetiredKey(key, "older-copy"), Value: retired}}}); err != nil {
				t.Fatal(err)
			}
			_, currentDigest, err := storage.LoadTrap(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			forced, err := PrepareCompactTrapProtection(ctx, engine, key, currentDigest, match)
			if err != nil || len(forced.Mutations) == 0 {
				t.Fatal("matched old history was ignored", err)
			}
			if err := engine.Commit(ctx, forced.Mutations); err != nil {
				t.Fatal(err)
			}
			for {
				pass, err := PrepareCompactFamilyRemovalPass(ctx, engine, forced.JobKey)
				if err != nil {
					t.Fatal(err)
				}
				if err := engine.Commit(ctx, pass.Mutations); err != nil {
					t.Fatal(err)
				}
				if pass.Complete {
					break
				}
			}
			again, _, err := storage.LoadTrap(ctx, key)
			if err != nil || !reflect.DeepEqual(again, got) {
				t.Fatal("retiring older history changed current clean evidence", err)
			}
		})
	}
}
