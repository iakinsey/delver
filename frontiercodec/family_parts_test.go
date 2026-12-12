package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
)

type faultFamilyEngine struct {
	Engine
	remaining int
}

func (e *faultFamilyEngine) Commit(ctx context.Context, rows []Mutation) error {
	if e.remaining == 0 {
		return errors.New("injected sync failure")
	}
	e.remaining--
	return e.Engine.Commit(ctx, rows)
}
func familyFixture(n int) []byte {
	sites := map[string]interface{}{}
	observations := []interface{}{}
	for i := 0; i < n; i++ {
		sites[fmt.Sprintf("site-%d.example", i)] = []uint64{uint64(i), ^uint64(0)}
		observations = append(observations, map[string]interface{}{"site": fmt.Sprintf("site-%d.example", i), "novelty": .125, "sequence": i})
	}
	raw, _ := json.Marshal(map[string]interface{}{"id": "family", "site_patterns": sites, "observations": observations, "fingerprint": []uint64{^uint64(0)}, "empty": []interface{}{}})
	return raw
}
func equalFamilyJSON(a, b []byte) bool {
	var x, y interface{}
	d := json.NewDecoder(bytes.NewReader(a))
	d.UseNumber()
	if d.Decode(&x) != nil {
		return false
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(&y) == nil && reflect.DeepEqual(x, y)
}
func TestFamilyPartsRetainMeasurementsReplayAndCollect(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			e, err := openEngine(kind, filepath.Join(t.TempDir(), "db"), 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			s := FamilyParts{e}
			old := familyFixture(100)
			hash, err := s.Apply(ctx, "trap/family/example", old, "", "initial")
			if err != nil {
				t.Fatal(err)
			}
			raw, digest, err := s.Load(ctx, "trap/family/example")
			if err != nil || digest != hash || !equalFamilyJSON(old, raw) {
				t.Fatal("window/fingerprint parity", err)
			}
			next := familyFixture(5)
			nextHash, err := s.Apply(ctx, "trap/family/example", next, hash, "next")
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 20; i++ {
				n, err := s.Collect(ctx, "trap/family/example")
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					break
				}
			}
			raw, digest, err = s.Load(ctx, "trap/family/example")
			if err != nil || digest != nextHash || !equalFamilyJSON(next, raw) {
				t.Fatal("GC changed retained evidence", err)
			}
			if _, err = s.Apply(ctx, "trap/family/example", old, "", "initial"); err != nil {
				t.Fatal("old replay must not overwrite newer evidence", err)
			}
			raw, _, _ = s.Load(ctx, "trap/family/example")
			if !equalFamilyJSON(next, raw) {
				t.Fatal("older replay replaced current window")
			}
			if _, err = s.Apply(ctx, "trap/family/example", old, hash, "stale-new-event"); err == nil {
				t.Fatal("stale predecessor accepted")
			}
		})
	}
}
func TestFamilyPartsInterruptedImportNeverPublishesIncompleteState(t *testing.T) {
	ctx := context.Background()
	e, err := openEngine("pebble", filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	s := FamilyParts{e}
	base := familyFixture(1)
	hash, err := s.Apply(ctx, "family", base, "", "base")
	if err != nil {
		t.Fatal(err)
	}
	failed := FamilyParts{&faultFamilyEngine{Engine: e, remaining: 2}}
	if _, err = failed.Apply(ctx, "family", familyFixture(200), hash, "large"); err == nil {
		t.Fatal("fault not reached")
	}
	raw, _, err := s.Load(ctx, "family")
	if err != nil || !equalFamilyJSON(base, raw) {
		t.Fatal("unfinished header became visible", err)
	}
	for i := 0; i < 20; i++ {
		n, err := s.Collect(ctx, "family")
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	if _, err = s.Apply(ctx, "family", familyFixture(200), hash, "large"); err != nil {
		t.Fatal("interrupted import not recoverable", err)
	}
}

type familyPointReads struct {
	Engine
	parts int
}

func (e *familyPointReads) Get(ctx context.Context, key []byte) ([]byte, error) {
	if bytes.Contains(key, []byte("/part/")) {
		e.parts++
	}
	return e.Engine.Get(ctx, key)
}

func TestFamilyWindowUpdateDoesNotRereadUnchangedPartsOrCreateGCDebt(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			e, err := openEngine(kind, filepath.Join(t.TempDir(), "db"), 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			counted := &familyPointReads{Engine: e}
			parts := FamilyParts{counted}
			ctx := context.Background()
			old := familyFixture(40)
			digest, err := parts.Apply(ctx, "family", old, "", "first")
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err = json.Unmarshal(old, &fields); err != nil {
				t.Fatal(err)
			}
			var observations []map[string]json.RawMessage
			if err = json.Unmarshal(fields["observations"], &observations); err != nil {
				t.Fatal(err)
			}
			observations[39]["novelty"] = json.RawMessage(`0.25`)
			fields["observations"], _ = json.Marshal(observations)
			next, _ := json.Marshal(fields)
			counted.parts = 0
			if _, err = parts.Apply(ctx, "family", next, digest, "second"); err != nil {
				t.Fatal(err)
			}
			if counted.parts != 1 {
				t.Fatalf("read %d parts for one changed observation", counted.parts)
			}
			if n, err := parts.Collect(ctx, "family"); err != nil || n != 0 {
				t.Fatal("ordinary update created GC debt", n, err)
			}
			actual, _, err := parts.Load(ctx, "family")
			if err != nil || !equalFamilyJSON(next, actual) {
				t.Fatal("window changed", err)
			}
		})
	}
}
