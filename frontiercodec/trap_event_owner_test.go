package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestResidentTrapEventsMatchLegacyStateAndDecisions(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(fmt.Sprintf("automatic=%v", automatic), func(t *testing.T) {
			testResidentTrapParity(t, automatic)
		})
	}
}

func testResidentTrapParity(t *testing.T, automatic bool) {
	for _, count := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx := context.Background()
			settings := trap.Default()
			settings.Automatic = automatic
			repeated := repetition.Default()
			repeated.Mode = "off"
			legacy, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir(), Traps: &settings, RepeatedPages: &repeated})
			if err != nil {
				t.Fatal(err)
			}
			defer legacy.Close()
			policy := checkedPolicy(t)
			legacy.SetProtection(policy)
			legacy.EnableEvidenceOwner()
			m, err := NewManifest("pebble", strings.Repeat("a", 64), count, 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(t.TempDir(), "db")
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { l.Close() }()
			d, err := NewResidentDetector(l, legacy.EvidenceConfiguration(), policy)
			if err != nil {
				t.Fatal(err)
			}
			sig := make(trap.HashVector, 64)
			for i := range sig {
				sig[i] = uint64(i + 1)
			}
			for i := 0; i < 125; i++ {
				host := fmt.Sprintf("member-%d.test", i%5)
				uri := fmt.Sprintf("https://%s/page-%d", host, i)
				o := trap.Observation{URI: uri, Site: host, Signature: sig, Tokens: 30, Links: 8, CrossSiteLinks: 1, Patterns: []uint64{1, 2, 3, 4, 5, 6, 7, 8}, Targets: []uint64{uint64(i*8 + 1), uint64(i*8 + 2)}, Destinations: []string{"member-0.test", "member-1.test", "member-2.test", "member-3.test", "member-4.test"}}
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, Host: host}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.AdversarialField: features.Adversarial{Structure: &o}}}
				id := fmt.Sprint(i)
				want, err := legacy.AccumulateEvidence(ctx, id, c, nil, true)
				if err != nil {
					t.Fatal(err)
				}
				got, err := d.AccumulateEvidence(ctx, id, c, nil, true)
				if err != nil || got != want {
					t.Fatal(i, got, want, err)
				}
				wantExcluded, err := legacy.EvidenceTrapExcluded(ctx, uri)
				if err != nil {
					t.Fatal(err)
				}
				gotExcluded, err := d.EvidenceTrapExcluded(ctx, uri)
				if err != nil || gotExcluded != wantExcluded {
					t.Fatal("exclusion decision", i, gotExcluded, wantExcluded, err)
				}
				if automatic && i == 124 && !gotExcluded {
					t.Fatal("positive fixture never excluded")
				}
				if _, err = d.AccumulateEvidence(ctx, id, c, nil, true); err != nil {
					t.Fatal("replay", i, err)
				}
				var exported bytes.Buffer
				if _, err := legacy.ReplayFamilies(ctx, &exported, func(string) bool { return false }); err != nil {
					t.Fatal(err)
				}
				dec := json.NewDecoder(&exported)
				for dec.More() {
					var row frontier.ReplayFamilyRecord
					if err := dec.Decode(&row); err != nil {
						t.Fatal(err)
					}
					if !strings.HasPrefix(row.Key, "trap/family/") {
						continue
					}
					var expected trap.Family
					if err = json.Unmarshal(row.Value, &expected); err != nil {
						t.Fatal(err)
					}
					owner, err := l.manifest.RouteFamily(row.Key)
					if err != nil {
						t.Fatal(err)
					}
					err = l.WithReadView(ctx, owner, func(reader Reader) error {
						actual, _, err := (FamilyParts{evidenceReaderEngine{reader}}).LoadTrap(ctx, row.Key)
						if err != nil {
							return err
						}
						if !reflect.DeepEqual(actual, expected) {
							return fmt.Errorf("family state differs at observation %d", i)
						}
						header, err := (FamilyParts{evidenceReaderEngine{reader}}).header(ctx, familyPrefix(row.Key))
						if err != nil {
							return err
						}
						if header.TrapLog == nil || header.TrapLog.Sequence == 0 || header.TrapLog.Sequence > uint64(i+1) || !automatic && header.TrapLog.Sequence != uint64(i+1) {
							return fmt.Errorf("compact sequence mismatch: %v", header.TrapLog)
						}
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				if i == 61 {
					if err = l.Close(); err != nil {
						t.Fatal(err)
					}
					l, err = Open(root)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = NewDetector(l, legacy.EvidenceConfiguration(), policy); err == nil {
						t.Fatal("legacy detector reopened compact family storage")
					}
					d, err = NewResidentDetector(l, legacy.EvidenceConfiguration(), policy)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestResidentTrapCacheReleasesMemoryAndRejectsLatePublication(t *testing.T) {
	pool := NewResidentMemory(1 << 20)
	c := &residentTrapOwners{cache: map[string]residentTrapCached{}, pool: pool}
	family := residentTrapFixture()
	c.remember("family", Owner{}, family, "first")
	if pool.Used() == 0 {
		t.Fatal("cache was not charged")
	}
	c.close()
	c.close()
	c.remember("late", Owner{}, family, "second")
	if pool.Used() != 0 || len(c.cache) != 0 {
		t.Fatal("closed cache retained or accepted state", pool.Used(), len(c.cache))
	}
}

// Exercise the actual detector transaction, not a standalone event primitive.
// A failed event write must never publish its prepared family into RAM. Recovery
// owns an uncertain commit and the original delivery remains idempotent.
type trapEventFailure struct {
	Engine
	after bool
}

func (e *trapEventFailure) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func (e *trapEventFailure) Commit(ctx context.Context, rows []Mutation) error {
	for _, row := range rows {
		if bytes.Contains(row.Key, []byte("/trap-log/event/")) {
			if e.after {
				if err := e.Engine.Commit(ctx, rows); err != nil {
					return err
				}
			}
			return fmt.Errorf("injected trap event sync failure")
		}
	}
	return e.Engine.Commit(ctx, rows)
}
func TestResidentTrapEventCommitFailureDoesNotPublishAndRecovers(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(fmt.Sprintf("after=%v", after), func(t *testing.T) {
			ctx := context.Background()
			policy := checkedPolicy(t)
			settings := trap.Default()
			settings.Automatic = false
			repeated := repetition.Default()
			repeated.Mode = "off"
			analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{Traps: &settings, RepeatedPages: &repeated})
			if err != nil {
				t.Fatal(err)
			}
			m, err := NewManifest("pebble", strings.Repeat("a", 64), 4, 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(t.TempDir(), "db")
			l, err := Create(root, m)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { l.Close() }()
			d, err := NewResidentDetector(l, analyzer, policy)
			if err != nil {
				t.Fatal(err)
			}
			observation := residentTrapObservation(1)
			composite := func(o trap.Observation) message.CompositeAnalysis {
				return message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: o.URI, Host: o.Site}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.AdversarialField: features.Adversarial{Structure: &o}}}
			}
			if _, err = d.AccumulateEvidence(ctx, "first", composite(observation), nil, true); err != nil {
				t.Fatal(err)
			}
			if len(d.trapCatalog.cache) != 1 {
				t.Fatal("missing committed owner")
			}
			var key string
			var original residentTrapCached
			for key, original = range d.trapCatalog.cache {
				break
			}
			observation = residentTrapObservation(2)
			expected := trap.AdvanceFamily(trapFamilyNext(original.family, observation.Site), observation, &settings).Family
			for _, shard := range l.shards {
				shard.engine = &trapEventFailure{Engine: shard.engine, after: after}
			}
			if _, err = d.AccumulateEvidence(ctx, "second", composite(observation), nil, true); err == nil {
				t.Fatal("uncertain write acknowledged")
			}
			if actual := d.trapCatalog.cache[key]; !reflect.DeepEqual(actual.family, original.family) || actual.digest != original.digest || actual.owner != original.owner || actual.charge != original.charge {
				t.Fatal("failed transaction published RAM state")
			}
			if _, err = d.AccumulateEvidence(ctx, "second", composite(observation), nil, true); err == nil {
				t.Fatal("fenced detector accepted work")
			}
			d.trapCatalog.close()
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			l, err = Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if err = l.recoverCheckedOperations(ctx, policy); err != nil {
				t.Fatal(err)
			}
			d, err = NewResidentDetector(l, analyzer, policy)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.AccumulateEvidence(ctx, "second", composite(observation), nil, true); err != nil {
				t.Fatal(err)
			}
			owner, err := l.manifest.RouteFamily(key)
			if err != nil {
				t.Fatal(err)
			}
			if err = l.WithReadView(ctx, owner, func(reader Reader) error {
				family, _, err := (FamilyParts{evidenceReaderEngine{reader}}).LoadTrap(ctx, key)
				if err != nil {
					return err
				}
				if !reflect.DeepEqual(family, expected) {
					return fmt.Errorf("recovery lost or repeated family observation")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
