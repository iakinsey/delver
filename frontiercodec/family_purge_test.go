package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

func TestDetectorFamilyPurgeResumesDurableTargetAndPreservesOtherFamilies(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "db")
	m, _ := NewManifest("pebble", strings.Repeat("b", 64), 4, 64<<20)
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	signature := make([]uint64, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	bad := trap.Family{ID: "bad", Signature: signature, SitePatterns: map[string][]uint64{"blocked.test": {1, 2}, "safe.test": {3, 4}}}
	for i := 0; i < 300; i++ {
		bad.Observations = append(bad.Observations, trap.Measurement{Site: "blocked.test", URI: "https://blocked.test/" + strings.Repeat("x", i%30) + string(rune('a'+i/30)), Links: i})
	}
	safe := trap.Family{ID: "safe", Signature: signature, SitePatterns: map[string][]uint64{"safe.test": {^uint64(0), 1}}, Observations: []trap.Measurement{{Site: "safe.test", URI: "https://safe.test/", Links: 30}}}
	rows := []frontier.ReplayDetectorRecord{}
	for _, family := range []trap.Family{bad, safe} {
		raw, _ := json.Marshal(family)
		rows = append(rows, frontier.ReplayDetectorRecord{Key: "trap/family/" + family.ID, Value: raw})
	}
	if err = l.ImportDetectorPage(ctx, m.SourceSHA256, rows, checkedPolicy(t)); err != nil {
		t.Fatal(err)
	}
	for _, family := range []trap.Family{bad, safe} {
		owner, _ := m.RouteFamily("trap/family/" + family.ID)
		var changes []Mutation
		for _, prefix := range trap.BandPrefixes("trap/band/", signature) {
			changes = append(changes, Mutation{Record: Record{append(prefix, []byte(family.ID)...), []byte("true")}})
		}
		if err = l.Commit(ctx, owner, changes); err != nil {
			t.Fatal(err)
		}
	}
	owner, _ := m.RouteFamily("trap/family/bad")
	original := l.shards[owner.Shard].engine
	l.shards[owner.Shard].engine = &checkedCommitFault{Engine: original, failAt: 2}
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if err = l.PurgeDetectorFamilies(ctx, match); err == nil || !strings.Contains(err.Error(), "synthetic checked commit fault") {
		t.Fatal("injected cleanup failure not exposed at expected boundary", err)
	}
	l.shards[owner.Shard].engine = original
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// Target persistence, rather than rerunning graph/evidence selection, must
	// finish deletion even when the caller no longer discovers another match.
	if err = l.PurgeDetectorFamilies(ctx, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	var remaining []Record
	if err = l.WithReadView(ctx, owner, func(r Reader) error {
		var e error
		remaining, e = r.Scan(ctx, []byte(familyPrefix("trap/family/bad")), nil, 1)
		return e
	}); err != nil || len(remaining) != 0 {
		t.Fatal("matching parts or receipts remain", err)
	}
	safeOwner, _ := m.RouteFamily("trap/family/safe")
	var got trap.Family
	if err = l.WithReadView(ctx, safeOwner, func(r Reader) error {
		var e error
		got, _, e = (FamilyParts{evidenceReaderEngine{r}}).LoadTrap(ctx, "trap/family/safe")
		return e
	}); err != nil || !reflect.DeepEqual(got, safe) {
		t.Fatal("unrelated evidence changed", err)
	}
	for _, prefix := range trap.BandPrefixes("trap/band/", signature) {
		if err = l.WithReadView(ctx, owner, func(r Reader) error {
			_, e := r.Get(ctx, append(prefix, []byte("bad")...))
			if !errors.Is(e, ErrNotFound) {
				return errors.New("stale trap reference survived")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDetectorFamilyPurgeFindsRetiredMetadataAfterHeadRemoval(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("c", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	key := "repeated/family/retired"
	family := repetition.FamilyState{Family: repetition.Family{ID: "retired"}, Prototype: repetition.Profile{URI: "https://blocked.test/", Text: []uint64{1, 2, ^uint64(0)}}}
	raw, _ := json.Marshal(family)
	if err = l.ImportDetectorPage(ctx, m.SourceSHA256, []frontier.ReplayDetectorRecord{{Key: key, Value: raw}}, checkedPolicy(t)); err != nil {
		t.Fatal(err)
	}
	owner, _ := m.RouteFamily(key)
	if err = l.WithOwner(owner, func(e Engine) error {
		tx := newEvidenceTransaction(ctx, e, "retire")
		if err := tx.Delete([]byte(key)); err != nil {
			return err
		}
		if err := tx.Seal(); err != nil {
			return err
		}
		return tx.buffer.Flush(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	if err = l.PurgeDetectorFamilies(ctx, func(raw string) bool { return strings.Contains(raw, "blocked.test") }); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range [][]byte{[]byte(familyPrefix(key)), familyRetiredPrefix(key)} {
		if err = l.WithReadView(ctx, owner, func(r Reader) error {
			rows, e := r.Scan(ctx, prefix, nil, 1)
			if e != nil {
				return e
			}
			if len(rows) != 0 {
				return errors.New("retired matching data remains")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDetectorFamilyPurgeRemovesAbandonedPartsFromUnrelatedActiveFamily(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("3", 64), 1, 16<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	key := "repeated/family/" + strings.Repeat("a", 64)
	safe := repetition.FamilyState{Family: repetition.Family{ID: strings.Repeat("a", 64), Representative: "https://safe.test/", Sites: 3}}
	raw, _ := json.Marshal(safe)
	owner, _ := m.RouteFamily(key)
	if err = l.WithOwner(owner, func(e Engine) error { _, err := (FamilyParts{e}).Apply(ctx, key, raw, "", "safe"); return err }); err != nil {
		t.Fatal(err)
	}
	part, _ := json.Marshal(repetition.Profile{URI: "https://blocked.test/old"})
	hash := familyHash(part)
	directory, _ := json.Marshal(key)
	garbage, _ := json.Marshal(familyGarbage{Parts: []string{hash}})
	if err = l.Commit(ctx, owner, []Mutation{{Record: Record{familyDirectoryKey(key), directory}}, {Record: Record{[]byte(familyPrefix(key) + "part/" + hash), part}}, {Record: Record{[]byte(familyPrefix(key) + "gc/prepare-abandoned"), garbage}}}); err != nil {
		t.Fatal(err)
	}
	if err = l.PurgeDetectorFamilies(ctx, func(s string) bool { return strings.Contains(s, "blocked.test") }); err != nil {
		t.Fatal(err)
	}
	if err = l.WithReadView(ctx, owner, func(r Reader) error {
		if _, err := r.Get(ctx, []byte(familyPrefix(key)+"part/"+hash)); !errors.Is(err, ErrNotFound) {
			t.Fatal("abandoned blocked part survived", err)
		}
		value, _, err := (FamilyParts{evidenceReaderEngine{r}}).LoadRepeated(ctx, key)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(value, safe) {
			t.Fatal("unrelated active family changed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
