package originfrontier

import (
	"fmt"
	"testing"
)

func TestBoundedHistoryDoesNotGrowWithHistory(t *testing.T) {
	h, err := NewBoundedHistory(4096)
	if err != nil {
		t.Fatal(err)
	}
	for i := uint64(0); i < 1000000; i++ {
		h.Insert(historyMix(i))
	}
	if h.Bytes() != 4096 || h.RetainedInsertions() > 1024 || h.evictions == 0 {
		t.Fatal("history grew", h.Bytes(), h.RetainedInsertions(), h.generation)
	}
	for i := uint64(999990); i < 1000000; i++ {
		if !h.Contains(historyMix(i)) {
			t.Fatal("recent inserted fingerprint missing")
		}
	}
	h.Clear()
	if h.Contains(historyMix(999999)) {
		t.Fatal("clear retained history")
	}
}
func TestFingerprintCacheDoesNotSuppressUnseenFingerprints(t *testing.T) {
	h, err := NewBoundedHistory(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	capacity := len(h.slots)
	for i := 0; i < capacity*4; i++ {
		h.Insert(historyMix(uint64(i)))
	}
	for i := 0; i < 1000000; i++ {
		if h.Contains(historyMix(uint64(i + capacity*5))) {
			t.Fatal("unseen fingerprint matched")
		}
	}
	if h.RetainedInsertions() > uint64(capacity) {
		t.Fatal("cache grew")
	}
}
func TestBoundedHistoryNeverSuppressesExactPendingOrExplicitSeed(t *testing.T) {
	c := NewCore()
	w := Work{ID: 1, URL: "http://fixture.test/page", Origin: "http://fixture.test", Site: "fixture.test", Depth: 5, Hops: 2}
	if _, err := c.Add(w); err != nil {
		t.Fatal(err)
	}
	c.Remember(w.Site, w.URL)
	if err := c.BoundHistory(4096); err != nil {
		t.Fatal(err)
	}
	better := w
	better.Hops = 1
	better.Depth = 0
	if _, eligible := c.autoWork(better, false); !eligible {
		t.Fatal("filter suppressed exact pending work")
	}
	c.Remove(w.ID)
	if _, eligible := c.autoWork(w, true); !eligible {
		t.Fatal("filter suppressed explicit seed")
	}
	if _, eligible := c.autoWork(w, false); eligible {
		t.Fatal("recent known work was not filtered")
	}
	if _, err := NewBoundedHistory(123); err == nil {
		t.Fatal(fmt.Sprint("invalid memory budget accepted"))
	}
}

func TestBoundedHistoryWarmRoundTrip(t *testing.T) {
	c := NewCore()
	c.Remember("fixture.test", "http://fixture.test/page")
	if err := c.BoundHistory(4096); err != nil {
		t.Fatal(err)
	}
	snapshot := c.WarmSnapshot()
	c.history.Clear()
	restored, err := RestoreWarm(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if !restored.wasSeen("fixture.test", "http://fixture.test/page") {
		t.Fatal("lost bounded history")
	}
	if restored.history.Bytes() != 4096 {
		t.Fatal("changed budget")
	}
	snapshot.History.Count = 1000000
	if _, err = RestoreWarm(snapshot); err == nil {
		t.Fatal("accepted corrupt history occupancy")
	}
}

func TestRestoredHistoryPreparationDoesNotResetKnownURLs(t *testing.T) {
	c := NewCore()
	c.Remember("fixture.test", "http://fixture.test/page")
	if err := c.BoundHistory(4096); err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreWarm(c.WarmSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if err = restored.BoundHistory(4096); err != nil {
		t.Fatal(err)
	}
	if !restored.wasSeen("fixture.test", "http://fixture.test/page") {
		t.Fatal("preparation reset a restored filter")
	}
	if err = restored.BoundHistory(8192); err == nil {
		t.Fatal("resized filter silently lost historical fingerprints")
	}
}

func TestFingerprintCachePreservesBetterColdPathsAndNormalProvenance(t *testing.T) {
	c := NewCore()
	if err := c.BoundHistory(4096); err != nil {
		t.Fatal(err)
	}
	w := Work{URL: "http://fixture.test/page", Site: "fixture.test", Origin: "http://fixture.test", Depth: 8, Hops: 3, Repeated: true}
	c.history.Pending(w)
	if _, ok := c.autoWork(w, false); ok {
		t.Fatal("unchanged cold pending path was not coalesced")
	}
	normal := w
	normal.Repeated = false
	if _, ok := c.autoWork(normal, false); !ok {
		t.Fatal("normal provenance was discarded")
	}
	better := w
	better.Depth = 2
	if _, ok := c.autoWork(better, false); !ok {
		t.Fatal("shallower path was discarded")
	}
	better = w
	better.Hops = 2
	better.Depth = 20
	if _, ok := c.autoWork(better, false); !ok {
		t.Fatal("lower-hop path was discarded")
	}
	c.Remember(w.Site, w.URL)
	if _, ok := c.autoWork(w, false); ok {
		t.Fatal("completed discovery was not suppressed")
	}
	if _, ok := c.autoWork(w, true); !ok {
		t.Fatal("explicit request was suppressed")
	}
}
