package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/protection"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRepeatedFrameNativeFenceCoversInheritedReferences(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("badger", strings.Repeat("a", 64), 4, 64<<20)
	m.DetectorFormat = 2
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.EnableConcurrentEvidence(); err != nil {
		t.Fatal(err)
	}
	if err = l.EnableRepeatedFrames(); err != nil {
		t.Fatal(err)
	}
	policy := checkedPolicy(t)
	f := repeatedFrameFixture()
	f.Evidence[0].URI = "https://inherited.test/page"
	prep := l.prepareEvidence(m.Owners[0])
	defer prep.Close()
	tx := prep.transaction(ctx, "late-frame", "same-policy")
	if err = tx.Write("repeated/family/test", f); err != nil {
		t.Fatal(err)
	}
	if err = tx.Seal(); err != nil {
		t.Fatal(err)
	}
	if err = tx.buffer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	op, err := prep.plan("late-frame", []string{"https://safe.test/"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, uri := range op.Refs {
		found = found || uri == f.Evidence[0].URI
	}
	if !found {
		t.Fatal("binary frame omitted an inherited URL fence")
	}
	cfg := policy.Configuration()
	if err = policy.Update(cfg.Revision, []protection.List{{ID: "late", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "inherited.test", Domain: true}}}}, cfg.Rules); err != nil {
		t.Fatal(err)
	}
	if err = l.commitCheckedOperation(ctx, op, policy); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("late blocked metadata committed", err)
	}
	if l.fenced.Load() {
		t.Fatal("rejected preparation fenced unrelated storage")
	}
	owner, _ := m.RouteFamily("repeated/family/test")
	if err = l.WithReadView(ctx, owner, func(r Reader) error {
		rows, err := r.Scan(ctx, []byte(familyPrefix("repeated/family/test")), nil, 1)
		if err == nil && len(rows) != 0 {
			t.Fatal("rejected frame published")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
func TestRepeatedFramePurgeDeletesFrameProjectionsAndRetiredParts(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("badger", strings.Repeat("a", 64), 4, 64<<20)
	m.DetectorFormat = 2
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, id := range []string{"bad", "safe"} {
		key := "repeated/family/" + id
		f := repeatedFrameFixture()
		if id == "bad" {
			f.Prototype.URI = "https://blocked.test/"
		}
		owner, _ := m.RouteFamily(key)
		err = l.WithOwner(owner, func(e Engine) error {
			directory, _ := json.Marshal(key)
			if err := e.Commit(ctx, []Mutation{{Record: Record{familyDirectoryKey(key), directory}}}); err != nil {
				return err
			}
			raw, _ := json.Marshal(f)
			old, err := (FamilyParts{e}).Apply(ctx, key, raw, "", "legacy")
			if err != nil {
				return err
			}
			_, err = (repeatedFramesStore{e}).Apply(ctx, key, f, old, "convert")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for replay := 0; replay < 2; replay++ {
		if err = l.PurgeDetectorFamilies(ctx, func(raw string) bool { return strings.Contains(raw, "blocked.test") }); err != nil {
			t.Fatal(err)
		}
	}
	owner, _ := m.RouteFamily("repeated/family/bad")
	if err = l.WithReadView(ctx, owner, func(r Reader) error {
		rows, err := r.Scan(ctx, []byte(familyPrefix("repeated/family/bad")), nil, 1)
		if err == nil && len(rows) != 0 {
			t.Fatal("frame/projection/legacy parts survived purge")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	owner, _ = m.RouteFamily("repeated/family/safe")
	if err = l.WithReadView(ctx, owner, func(r Reader) error {
		got, _, err := (repeatedFramesStore{evidenceReaderEngine{r}}).Load(ctx, "repeated/family/safe")
		if err == nil && !reflect.DeepEqual(got, repeatedFrameFixture()) {
			t.Fatal("unrelated family changed")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
