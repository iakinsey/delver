package frontier

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
)

func readCacheFixture(t *testing.T) *Store {
	t.Helper()
	settings := repetition.Default()
	s, err := OpenStore(StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.EnableEvidenceOwner()
	return s
}
func putReadCacheFixture(s *Store, exempt bool) error {
	return s.update(func(tx *badger.Txn) error {
		p := repeatedPage{ID: 7, URI: "https://source.test/page", Site: "source.test", Family: "family", Event: "event", Epoch: s.repeatedEpoch}
		if err := write(tx, "repeated/page/"+repeatedPageKey(p.URI), p); err != nil {
			return err
		}
		if err := write(tx, fmt.Sprintf("repeated/source/%020d", p.ID), p); err != nil {
			return err
		}
		h := repeatedSite{Host: repetition.Host{Epoch: s.repeatedEpoch}, Window: []repeatedObservation{{URI: p.URI, Family: p.Family, Eligible: true}}}
		if err := write(tx, "repeated/site/"+p.Site, h); err != nil {
			return err
		}
		return write(tx, "repeated/family/family", repeatedFamily{Family: repetition.Family{ID: "family", Epoch: s.repeatedEpoch, SupportSites: 3, Exempt: exempt}})
	})
}
func TestCommittedReadCacheReusesOnlyItsOwnSnapshot(t *testing.T) {
	s := readCacheFixture(t)
	ctx := context.Background()
	uri := "https://source.test/page"
	if id, _, err := s.EvidenceSource(ctx, uri); err != nil || id != 0 {
		t.Fatal(id, err)
	}
	if err := putReadCacheFixture(s, false); err != nil {
		t.Fatal(err)
	}
	var first *repeatedReadCache
	for pass := 0; pass < 2; pass++ {
		err := s.boundedReadView(func(tx *badger.Txn) error {
			c := s.repeatedReadClassifier(tx)
			id, err := c.reference(uri)
			if err != nil {
				return err
			}
			active, err := c.source(id)
			if err != nil || id != 7 || !active {
				t.Fatal("current classification changed", id, active, err)
			}
			if pass == 0 {
				first = c.shared
				if first == nil || len(c.hosts) != 1 {
					t.Fatal("fixture did not decode source")
				}
			} else if c.shared != first || len(c.hosts) != 0 || len(c.rawHosts) != 0 {
				t.Fatal("classification windows decoded again in same revision")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := putReadCacheFixture(s, true); err != nil {
		t.Fatal(err)
	}
	if id, active, err := s.EvidenceSource(ctx, uri); err != nil || id != 7 || active {
		t.Fatal("old allowance survived a new evidence revision", id, active, err)
	}
	if err := putReadCacheFixture(s, false); err != nil {
		t.Fatal(err)
	}
	if id, active, err := s.EvidenceSource(ctx, uri); err != nil || id != 7 || !active {
		t.Fatal("exemption removal did not recover", id, active, err)
	}
}

func TestCommittedReadCacheHasFixedCardinalityAndURIByteBounds(t *testing.T) {
	shared := &repeatedReadCache{sources: map[int64]bool{}, families: map[string]bool{}, references: map[string]int64{}}
	c := &repeatedClassifier{shared: shared, sources: map[int64]bool{}, families: map[string]bool{}, references: map[string]int64{}}
	for i := 0; i < 10000; i++ {
		c.rememberSource(int64(i), true)
		c.rememberFamily(fmt.Sprint(i), true)
		c.rememberReference(fmt.Sprint(i)+strings.Repeat("x", 1024), int64(i))
	}
	c.rememberFamily(strings.Repeat("large", 100), true)
	if len(shared.sources) != 4096 || len(shared.families) != 256 || len(shared.references) > 256 || shared.referenceBytes > 64<<10 {
		t.Fatal("snapshot cache exceeded its working bounds", len(shared.sources), len(shared.families), len(shared.references), shared.referenceBytes)
	}
	if len(c.sources) != 10000 || len(c.references) != 10000 || len(c.families) != 10001 {
		t.Fatal("cache saturation discarded current-call results")
	}
}

func TestCommittedReadCacheConcurrentReadersAndRevisions(t *testing.T) {
	s := readCacheFixture(t)
	if err := putReadCacheFixture(s, false); err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for n := 0; n < 80; n++ {
				id, _, err := s.EvidenceSource(context.Background(), "https://source.test/page")
				if err != nil || id != 7 {
					t.Error("source lookup changed", id, err)
					return
				}
			}
		}()
	}
	for i := 0; i < 80; i++ {
		if err := putReadCacheFixture(s, i%2 == 0); err != nil {
			t.Fatal(err)
		}
	}
	wait.Wait()
}

func TestCommittedReadCacheScopesClassifierSettingsWithoutAWrite(t *testing.T) {
	s := readCacheFixture(t)
	if err := putReadCacheFixture(s, false); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	uri := "https://source.test/page"
	_, active, err := s.EvidenceSource(ctx, uri)
	if err != nil || !active {
		t.Fatal(active, err)
	}
	s.params.RepeatedPages.MinimumSites = 4
	_, active, err = s.EvidenceSource(ctx, uri)
	if err != nil || active {
		t.Fatal("cached threshold survived settings change", active, err)
	}
	s.params.RepeatedPages.MinimumSites = 3
	epoch := s.repeatedEpoch
	s.repeatedEpoch = "other-classifier"
	_, active, err = s.EvidenceSource(ctx, uri)
	if err != nil || active {
		t.Fatal("cached classification survived epoch change", active, err)
	}
	s.repeatedEpoch = epoch
	_, active, err = s.EvidenceSource(ctx, uri)
	if err != nil || !active {
		t.Fatal("classification did not recover", active, err)
	}
}
