package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

func TestEvidenceTransactionSharedDetectorAcrossEngines(t *testing.T) {
	testEvidenceTransactionSharedDetector(t, false)
}
func TestRepeatedFrameSharedDetectorAcrossEngines(t *testing.T) {
	testEvidenceTransactionSharedDetector(t, true)
}
func testEvidenceTransactionSharedDetector(t *testing.T, frames bool) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			e, err := openEngine(kind, filepath.Join(t.TempDir(), "db"), 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			settings := repetition.Default()
			clock := func() time.Time { return time.Unix(1800000000, 0) }
			analyzer := frontier.EvidenceAnalyzer{Repeated: settings, Epoch: "same-policy", Clock: clock}
			signature := make(trap.HashVector, 64)
			for i := range signature {
				signature[i] = uint64(i + 1)
			}
			var family string
			for step := 0; step < 6; step++ {
				p := repetition.Profile{URI: fmt.Sprintf("https://site-%d.test/page", step), Site: fmt.Sprintf("site-%d.test", step), Event: fmt.Sprint(step), Timestamp: int64(step + 1), Structure: signature, Text: signature, Destinations: repetition.DestinationVector{}}
				tx := newEvidenceTransaction(ctx, e, fmt.Sprint(step))
				tx.frames = frames
				tx.allocate = func(uri, site string) (int64, error) { return int64(9007199254740993 + step), nil }
				tx.routing = func() error { return tx.Increment("test/routing", 1) }
				tx.project = func(u repetition.Update) error { return tx.Write("test/project/"+p.Site, u) }
				if err = analyzer.ObserveRepeated(tx, p, "", true, 0); err != nil {
					t.Fatal(step, err)
				}
				// An analysis must never publish before its owner commits.
				if _, err = e.Get(ctx, []byte("repeated/site/"+p.Site)); err != ErrNotFound {
					t.Fatal("analysis committed early", err)
				}
				var state repetition.SiteState
				if err = tx.Read("repeated/site/"+p.Site, &state); err != nil {
					t.Fatal(err)
				}
				if step == 0 {
					family = state.Family
				}
				if state.Family != family {
					t.Fatal("equivalent profile split")
				}
				var before repetition.FamilyState
				if err = tx.Read("repeated/family/"+family, &before); err != nil {
					t.Fatal(err)
				}
				if err = tx.Seal(); err != nil {
					t.Fatal(err)
				}
				if err = tx.buffer.Flush(ctx); err != nil {
					t.Fatal(err)
				}
				got, _, err := (FamilyParts{e}).LoadRepeated(ctx, "repeated/family/"+family)
				if err != nil || !reflect.DeepEqual(got, before) {
					t.Fatal("sealed evidence changed", err)
				}
				// Replaying the same delivery must not duplicate counts or window entries.
				replay := newEvidenceTransaction(ctx, e, "replay-"+fmt.Sprint(step))
				replay.frames = frames
				if err = analyzer.ObserveRepeated(replay, p, "", true, 0); err != nil {
					t.Fatal("replay", err)
				}
				if len(replay.buffer.writes) != 0 || len(replay.families) != 0 {
					t.Fatal("replay recreated mutations")
				}
			}
			tx := newEvidenceTransaction(ctx, e, "inspect")
			tx.frames = frames
			if active, err := analyzer.RepeatedFamilyActive(tx, family); err != nil || !active {
				t.Fatal("confirmed family inactive", err)
			}
			f, complete, err := tx.ReadRepeatedCandidate(family, false)
			if err != nil || complete || f.ID != family {
				t.Fatal("prototype candidate", err)
			}
			if len(f.Evidence) != 0 {
				t.Fatal("prototype read loaded windows")
			}
			source := analyzer.NewClassifier(tx)
			for step := 0; step < 6; step++ {
				normal, err := source.Source(int64(9007199254740993 + step))
				if err != nil || !normal {
					t.Fatal("source classification", step, normal, err)
				}
			}
		})
	}
}

func TestEvidenceTransactionCoalescesFamilyWritesAndRequiresOwners(t *testing.T) {
	ctx := context.Background()
	e, err := openEngine("pebble", filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	tx := newEvidenceTransaction(ctx, e, "one-operation")
	if _, err = tx.AllocateSourceID("https://a.test/", "a.test"); err == nil {
		t.Fatal("missing source owner accepted")
	}
	if err = tx.MarkRouting(); err == nil {
		t.Fatal("missing routing owner accepted")
	}
	if err = tx.Project(repetition.Update{}); err == nil {
		t.Fatal("missing projection owner accepted")
	}
	for i := 0; i < 3; i++ {
		if err = tx.Write("repeated/family/f", repetition.FamilyState{Family: repetition.Family{ID: "f", Sites: i}}); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Seal(); err != nil {
		t.Fatal(err)
	}
	if _, err = e.Get(ctx, []byte(familyPrefix("repeated/family/f")+"head")); err != ErrNotFound {
		t.Fatal("seal committed early", err)
	}
	if err = tx.buffer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	raw, _, err := (FamilyParts{e}).Load(ctx, "repeated/family/f")
	if err != nil {
		t.Fatal(err)
	}
	var got repetition.FamilyState
	if err = json.Unmarshal(raw, &got); err != nil || got.Sites != 2 {
		t.Fatal("intermediate family published", got.Sites, err)
	}
}

func TestEvidenceTransactionFamilyRetirementIsAtomicAndCollectable(t *testing.T) {
	ctx := context.Background()
	e, err := openEngine("pebble", filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	key := "repeated/family/old"
	raw := familyFixture(160)
	if _, err = (FamilyParts{e}).Apply(ctx, key, raw, "", "original"); err != nil {
		t.Fatal(err)
	}
	tx := newEvidenceTransaction(ctx, e, "retire")
	if err = tx.Exists([]byte(key)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Delete([]byte(key)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Exists([]byte(key)); err != frontier.ErrEvidenceMissing {
		t.Fatal("transaction still sees retired family", err)
	}
	if err = tx.Seal(); err != nil {
		t.Fatal(err)
	}
	if _, _, err = (FamilyParts{e}).Load(ctx, key); err != nil {
		t.Fatal("retired before owner commit", err)
	}
	if err = tx.buffer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err = (FamilyParts{e}).Load(ctx, key); err != ErrNotFound {
		t.Fatal("retirement invisible", err)
	}
	for pass := 0; pass < 10; pass++ {
		n, err := (FamilyParts{e}).Collect(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	rows, err := e.Scan(ctx, []byte(familyPrefix(key)+"part/"), nil, 1)
	if err != nil || len(rows) != 0 {
		t.Fatal("retired evidence remains", err)
	}
	// Durable replay receipts are intentionally retained independently of parts.
	rows, err = e.Scan(ctx, []byte(familyPrefix(key)+"receipt/"), nil, 1)
	if err != nil || len(rows) != 1 {
		t.Fatal("retirement lost replay identity", err)
	}
}

func TestEvidenceTransactionInvalidatesReplacedHostRouting(t *testing.T) {
	ctx := context.Background()
	e, err := openEngine("pebble", filepath.Join(t.TempDir(), "db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, remove := range []bool{false, true} {
		tx := newEvidenceTransaction(ctx, e, "seed")
		if err = tx.StageRepeatedHostRouting("a.test", frontier.HostRouting{Format: 1, Epoch: "old", Hosts: map[string]string{"a.test": "f"}}); err != nil {
			t.Fatal(err)
		}
		if err = tx.buffer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		tx = newEvidenceTransaction(ctx, e, "replace")
		if remove {
			err = tx.Delete([]byte("repeated/site/a.test"))
		} else {
			err = tx.Write("repeated/site/a.test", repetition.SiteState{})
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err = e.Get(ctx, []byte("native/repeated-host-routing/a.test")); err != nil {
			t.Fatal("uncommitted invalidation escaped", err)
		}
		if err = tx.buffer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err = e.Get(ctx, []byte("native/repeated-host-routing/a.test")); err != ErrNotFound {
			t.Fatal("stale routing survived replacement", err)
		}
	}
}
