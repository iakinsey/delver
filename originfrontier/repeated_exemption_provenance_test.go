package originfrontier

import (
	"reflect"
	"testing"
)

func TestExemptRepeatedWorkRetainsIndependentNormalDiscovery(t *testing.T) {
	for _, classes := range []bool{false, true} {
		c := NewCore()
		if classes {
			if err := c.enableClasses(); err != nil {
				t.Fatal(err)
			}
		}
		w := Work{ID: 1, URL: "https://destination.test/", Origin: "https://destination.test", Site: "destination.test", Source: "https://repeated.test/page", Depth: 2, Hops: 1, RepeatedExempt: true}
		if _, err := c.Add(w); err != nil {
			t.Fatal(err)
		}
		replay := w
		replay.RepeatedExempt, replay.Repeated = false, true
		if _, err := c.Add(replay); err != nil {
			t.Fatal(err)
		}
		got := c.entries[1].work
		if got.Repeated || !got.RepeatedExempt {
			t.Fatal("old repeated replay overrode the exemption", got)
		}
		normal := w
		normal.RepeatedExempt = false
		normal.Source = "https://independent.test/page"
		if _, err := c.Add(normal); err != nil {
			t.Fatal(err)
		}
		got = c.entries[1].work
		if got.Repeated || got.RepeatedExempt || got.ID != w.ID || got.Depth != w.Depth || got.Hops != w.Hops {
			t.Fatal("independent normal provenance was lost", got)
		}
		if _, err := c.Add(w); err != nil {
			t.Fatal(err)
		}
		got = c.entries[1].work
		if got.Repeated || got.RepeatedExempt {
			t.Fatal("late exempt replay erased independent provenance", got)
		}
	}
}

func TestExemptRepeatedFingerprintAndPageRoundTrips(t *testing.T) {
	w := Work{ID: 1, URL: "https://destination.test/page", Origin: "https://destination.test", Site: "destination.test", Source: "https://source.test/page", Depth: 2, Hops: 1, RepeatedExempt: true}
	raw, err := encodePage([]Work{w})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := decodePage(raw)
	if err != nil || !reflect.DeepEqual(rows, []Work{w}) {
		t.Fatal("page did not retain exemption provenance", rows, err)
	}
	history, err := NewBoundedHistory(1024)
	if err != nil {
		t.Fatal(err)
	}
	history.Pending(w)
	normal := w
	normal.RepeatedExempt = false
	if history.Suppresses(normal) {
		t.Fatal("cache suppressed an independent normal discovery")
	}
	if !history.Suppresses(w) {
		t.Fatal("identical exempt replay bypassed cache")
	}
	restored, err := restoreHistory(history.snapshot())
	if err != nil || restored.Suppresses(normal) || !restored.Suppresses(w) {
		t.Fatal("cache restart changed provenance", err)
	}
	legacy := history.snapshot()
	legacy.Version = 2
	if _, err := restoreHistory(legacy); err == nil {
		t.Fatal("legacy cache accepted an unsupported priority bit")
	}
	history.Pending(normal)
	legacy = history.snapshot()
	legacy.Version = 2
	if _, err := restoreHistory(legacy); err != nil {
		t.Fatal("existing ordinary cache stopped being readable", err)
	}
	w.Repeated = true
	if _, err := encodePage([]Work{w}); err == nil {
		t.Fatal("conflicting scheduling priorities accepted")
	}
}
