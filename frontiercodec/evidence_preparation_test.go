package frontiercodec

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

func TestPreparedDetectorPreservesDecisionsAcrossPhysicalShards(t *testing.T) {
	testPreparedDetectorAcrossShards(t, false)
}
func TestRepeatedFramePreparedDetectorAcrossShards(t *testing.T) {
	testPreparedDetectorAcrossShards(t, true)
}
func testPreparedDetectorAcrossShards(t *testing.T, frames bool) {
	for _, count := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest("pebble", strings.Repeat("a", 64), count, 64<<20)
			if frames {
				m.DetectorFormat = 2
			}
			root := filepath.Join(t.TempDir(), "db")
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { l.Close() }()
			if frames {
				if err = l.EnableConcurrentEvidence(); err != nil {
					t.Fatal(err)
				}
				if err = l.EnableRepeatedFrames(); err != nil {
					t.Fatal(err)
				}
			}
			analyzer := frontier.EvidenceAnalyzer{Repeated: repetition.Default(), Epoch: "epoch", Clock: func() time.Time { return time.Unix(1800000000, 0) }}
			signature := make(trap.HashVector, 64)
			for i := range signature {
				signature[i] = uint64(i + 1)
			}
			var family string
			for step := 0; step < 6; step++ {
				uri := fmt.Sprintf("https://site-%d.test/page", step)
				site := fmt.Sprintf("site-%d.test", step)
				owner, err := m.RouteCanonicalSite(site)
				if err != nil {
					t.Fatal(err)
				}
				prep := l.prepareEvidence(owner)
				tx := newEvidenceTransaction(ctx, prep, fmt.Sprint(step))
				tx.frames = frames
				tx.allocate = func(string, string) (int64, error) { return int64(9007199254740993 + step), nil }
				tx.routing = func() error { return tx.Increment("native/evidence-routing", 1) }
				tx.project = func(u repetition.Update) error { return tx.Write("native/evidence-outbox/"+fmt.Sprint(step), u) }
				p := repetition.Profile{URI: uri, Site: site, Event: fmt.Sprint(step), Timestamp: int64(step + 1), Structure: signature, Text: signature, Destinations: repetition.DestinationVector{}}
				if err = analyzer.ObserveRepeated(tx, p, "", true, 0); err != nil {
					prep.Close()
					t.Fatal(step, err)
				}
				var state repetition.SiteState
				if err = tx.Read("repeated/site/"+site, &state); err != nil {
					prep.Close()
					t.Fatal(err)
				}
				if step == 0 {
					family = state.Family
				}
				if family != state.Family {
					prep.Close()
					t.Fatal("shard placement changed family")
				}
				if err = tx.Seal(); err != nil {
					prep.Close()
					t.Fatal(err)
				}
				if err = tx.buffer.Flush(ctx); err != nil {
					prep.Close()
					t.Fatal(err)
				}
				op, err := prep.plan(fmt.Sprint(step), []string{uri})
				if err != nil {
					t.Fatal(err)
				}
				if err = l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err != nil {
					t.Fatal(step, err)
				}
			}
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			prep := l.prepareEvidence(m.Owners[0])
			defer prep.Close()
			tx := newEvidenceTransaction(ctx, prep, "inspect")
			tx.frames = frames
			if active, err := analyzer.RepeatedFamilyActive(tx, family); err != nil || !active {
				t.Fatal("confirmed family lost after restart", active, err)
			}
			lookup := analyzer.NewClassifier(tx)
			for step := 0; step < 6; step++ {
				repeated, err := lookup.Source(int64(9007199254740993 + step))
				if err != nil || !repeated {
					t.Fatal("source priority changed", step, repeated, err)
				}
			}
			if err = prep.Close(); err != nil {
				t.Fatal(err)
			}
			detector, err := NewDetector(l, analyzer, checkedPolicy(t))
			if err != nil {
				t.Fatal(err)
			}
			for step := 0; step < 6; step++ {
				uri := fmt.Sprintf("https://site-%d.test/page", step)
				id, repeated, err := detector.EvidenceSource(ctx, uri)
				if err != nil || id != int64(9007199254740993+step) || !repeated {
					t.Fatal("native source lookup changed", id, repeated, err)
				}
			}
			origin := "https://site-0.test/page"
			candidate := frontier.Candidate{Request: message.FetcherRequest{URI: "https://target.test/", Origin: origin}}
			classified, err := detector.ClassifyEvidenceCandidate(ctx, candidate, origin)
			if err != nil || !classified.Repeated || classified.NormalPinned {
				t.Fatal("source provenance classification changed", err)
			}
			seeded, err := detector.ClassifyEvidenceCandidate(ctx, candidate, "")
			if err != nil || seeded.Repeated || !seeded.NormalPinned {
				t.Fatal("seed provenance lost normal priority", err)
			}

		})
	}
}

func TestPreparedEvidenceRejectsMovementAndConcurrentChanges(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("c", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	key := []byte("repeated/site/example.test")
	owner, _ := m.RouteCanonicalSite("example.test")
	makePlan := func(id string) checkedOperation {
		prep := l.prepareEvidence(owner)
		if _, err := prep.Get(ctx, key); err != ErrNotFound {
			prep.Close()
			t.Fatal(err)
		}
		if err := prep.Commit(ctx, []Mutation{{Record: Record{key, []byte(`{"family":"f"}`)}}}); err != nil {
			prep.Close()
			t.Fatal(err)
		}
		op, err := prep.plan(id, []string{"https://example.test/"})
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	op := makePlan("stale")
	if err = l.Commit(ctx, owner, []Mutation{{Record: Record{key, []byte(`{"family":"other"}`)}}}); err != nil {
		t.Fatal(err)
	}
	if err = l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err != ErrReadChanged {
		t.Fatal("concurrent change overwritten", err)
	}
	if err = l.Commit(ctx, owner, []Mutation{{Record: Record{Key: key}, Delete: true}}); err != nil {
		t.Fatal(err)
	}
	op = makePlan("move")
	if _, _, err = l.MoveShard(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err = l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err != ErrStaleOwner {
		t.Fatal("stale owner admitted", err)
	}
}

func TestPreparedEvidenceSourceRangesDoNotCollideWithURLLeases(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("f", 64), 4, 64<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	site := "example.test"
	owner, _ := m.RouteCanonicalSite(site)
	bucket, _ := m.CanonicalSiteBucket(site)
	prepare := func(operation string) (checkedOperation, int64) {
		p := l.prepareEvidence(owner)
		tx := p.transaction(ctx, operation, "epoch")
		first, err := tx.AllocateSourceID("https://example.test/one", site)
		if err != nil {
			p.Close()
			t.Fatal(err)
		}
		second, err := tx.AllocateSourceID("https://example.test/two", site)
		if err != nil || second != first+1 {
			p.Close()
			t.Fatal("range not reused within transaction", err)
		}
		if err = tx.buffer.Flush(ctx); err != nil {
			p.Close()
			t.Fatal(err)
		}
		op, err := p.plan(operation, []string{"https://example.test/"})
		if err != nil {
			t.Fatal(err)
		}
		return op, first
	}
	first, id := prepare("first")
	stale, staleID := prepare("concurrent")
	if staleID != id {
		t.Fatal("uncommitted preparation changed allocation")
	}
	if err = l.commitCheckedOperation(ctx, first, checkedPolicy(t)); err != nil {
		t.Fatal(err)
	}
	if err = l.commitCheckedOperation(ctx, stale, checkedPolicy(t)); err != ErrReadChanged {
		t.Fatal("concurrent allocation accepted", err)
	}
	if err = l.WithOwner(owner, func(e Engine) error { return l.reserveInternRanges(ctx, owner, e, map[uint16]int{bucket: 2}) }); err != nil {
		t.Fatal(err)
	}
	urlRange := l.shards[owner.Shard].idRanges[bucket]
	next, nextID := prepare("after-url")
	if nextID <= id || nextID >= int64(urlRange.Next) && nextID < int64(urlRange.End) {
		t.Fatal("source ID collided with URL lease")
	}
	if err = l.commitCheckedOperation(ctx, next, checkedPolicy(t)); err != nil {
		t.Fatal(err)
	}
}

func TestPreparedTrapDecisionsAndEvidenceSurviveSharding(t *testing.T) {
	for _, count := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx := context.Background()
			m, _ := NewManifest("pebble", strings.Repeat("8", 64), count, 64<<20)
			l, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			settings := trap.Default()
			settings.MinimumSamples = 2
			settings.SiteWindow = 4
			settings.FamilyWindow = 20
			analyzer := frontier.EvidenceAnalyzer{Traps: &settings, Clock: func() time.Time { return time.Unix(1800000000, 0) }}
			signature := make(trap.HashVector, 64)
			for i := range signature {
				signature[i] = uint64(i + 1)
			}
			encoded, _ := json.Marshal(signature)
			digest := sha256.Sum256(encoded)
			familyID := fmt.Sprintf("%x", digest[:12])
			key := "trap/family/" + familyID
			expected := trap.Family{ID: familyID, Signature: signature}
			blockedSites := map[string]bool{}
			for step := 0; step < 18; step++ {
				site := fmt.Sprintf("site-%d.test", step%3)
				uri := "https://" + site + "/page"
				o := trap.Observation{Site: site, URI: uri, Signature: signature, Patterns: []uint64{1, 2, 3, 4}, Targets: []uint64{uint64(step*3 + 9), uint64(step*3 + 10), uint64(step*3 + 11)}, Destinations: []string{"site-0.test", "site-1.test", "site-2.test"}, Links: 20, Tokens: 30, CrossSiteLinks: 1}
				expectedBlocked := blockedSites[site]
				if !expectedBlocked {
					next := trap.AdvanceFamily(expected, o, &settings)
					expected = next.Family
					if len(next.Eligible) >= 3 {
						for eligible := range next.Eligible {
							blockedSites[eligible] = true
						}
						expectedBlocked = blockedSites[site]
					}
				}
				owner, _ := m.RouteCanonicalSite(site)
				prep := l.prepareEvidence(owner)
				tx := prep.transaction(ctx, fmt.Sprint(step), "epoch")
				blocked, changed := false, false
				if err = analyzer.PrepareTrap(tx, o, &blocked, &changed); err != nil {
					prep.Close()
					t.Fatal(err)
				}
				if blocked != expectedBlocked {
					prep.Close()
					t.Fatal("trap decision changed", step)
				}
				if changed {
					if err = tx.Seal(); err != nil {
						prep.Close()
						t.Fatal(err)
					}
					if err = tx.buffer.Flush(ctx); err != nil {
						prep.Close()
						t.Fatal(err)
					}
					op, err := prep.plan(fmt.Sprint(step), []string{uri})
					if err != nil {
						t.Fatal(err)
					}
					if err = l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err != nil {
						t.Fatal(err)
					}
				} else {
					prep.Close()
				}
				inspect := l.prepareEvidence(owner)
				read := newEvidenceTransaction(ctx, inspect, "inspect")
				var got trap.Family
				err = read.Read(key, &got)
				inspect.Close()
				if err != nil || !reflect.DeepEqual(got, expected) {
					t.Fatal("trap retained evidence changed", step, err)
				}
			}
			if len(blockedSites) != 3 {
				t.Fatal("controlled trap was not detected")
			}
		})
	}
}

func TestExactEvidenceReadBudgetAndDuplicateStability(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("4", 64), 1, 16<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	raw := []byte(strings.Repeat("1", 60<<10))
	for i := 0; i < 5; i++ {
		if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte(fmt.Sprintf("native/evidence-outbox/%d", i)), raw}}}); err != nil {
			t.Fatal(err)
		}
	}
	p := l.prepareEvidence(m.Owners[0])
	p.exactReads = true
	for i := 0; i < 5; i++ {
		if _, err = p.Get(ctx, []byte(fmt.Sprintf("native/evidence-outbox/%d", i))); err != nil {
			p.Close()
			t.Fatal(err)
		}
	}
	if p.expectedBytes > 256<<10 {
		p.Close()
		t.Fatal("exact read set exceeded byte bound")
	}
	if _, err = p.Get(ctx, []byte("native/evidence-outbox/0")); err != nil {
		p.Close()
		t.Fatal("duplicate changed comparison mode after saturation", err)
	}
	op, err := p.plan("query", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.validateEvidenceReads(ctx, op); err != nil {
		t.Fatal(err)
	}
	changed := append([]byte(nil), raw...)
	changed[0] = '2'
	if err = l.Commit(ctx, m.Owners[0], []Mutation{{Record: Record{[]byte("native/evidence-outbox/0"), changed}}}); err != nil {
		t.Fatal(err)
	}
	if err = l.validateEvidenceReads(ctx, op); err != ErrReadChanged {
		t.Fatal("exact read accepted changed bytes", err)
	}
}

func TestEvidenceManifestSnapshotIsSharedAndChangesAfterMovement(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("5", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	first, second := l.prepareEvidence(m.Owners[0]), l.prepareEvidence(m.Owners[0])
	defer first.Close()
	defer second.Close()
	if first.manifest != second.manifest {
		t.Fatal("point preparations copied immutable bucket mapping")
	}
	next, _, err := l.MoveShard(ctx, m.Owners[0])
	if err != nil {
		t.Fatal(err)
	}
	third := l.prepareEvidence(next)
	defer third.Close()
	if third.manifest == first.manifest || third.manifest.Owners[0] != next || first.manifest.Owners[0] != m.Owners[0] {
		t.Fatal("movement mutated old manifest view or failed to publish new owner")
	}
}

func TestPreparedOutboxUsesDurableLocalCommitOrder(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("8", 64), 2, 32<<20)
	root := filepath.Join(t.TempDir(), "db")
	l, err := Create(root, m)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { l.Close() }()
	for i, operation := range []string{"z-before", "a-after"} {
		prep := l.prepareEvidence(m.Owners[0])
		tx := prep.transaction(ctx, operation, "epoch")
		if err = tx.Project(repetition.Update{Host: &repetition.Host{Host: operation}}); err != nil {
			t.Fatal(err)
		}
		if err = tx.buffer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		op, err := prep.plan(operation, []string{"https://safe.test/"})
		if err != nil {
			t.Fatal(err)
		}
		if err = l.commitCheckedOperation(ctx, op, checkedPolicy(t)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = l.WithReadView(ctx, m.Owners[0], func(r Reader) error {
		rows, err := r.Scan(ctx, []byte("native/evidence-outbox/"), nil, 3)
		if err != nil {
			return err
		}
		if len(rows) != 2 {
			t.Fatalf("outbox count %d", len(rows))
		}
		for i, want := range []string{"z-before", "a-after"} {
			if string(rows[i].Key) != fmt.Sprintf("native/evidence-outbox/%020d", i+1) {
				t.Fatal("nonmonotonic outbox", string(rows[i].Key))
			}
			var u repetition.Update
			if err = json.Unmarshal(rows[i].Value, &u); err != nil {
				return err
			}
			if u.Host == nil || u.Host.Host != want || u.Revision != 0 || u.Epoch != "epoch" {
				t.Fatal("outbox order or global revision changed", u)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
