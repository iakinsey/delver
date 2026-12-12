package flow

import (
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestSnapshotRetainsWindowValuesCountsAndRingOrder(t *testing.T) {
	p := testPolicy()
	p.MetricsSamples = 64
	c := controller(t, "window", p)
	for i := 128; i >= 1; i-- {
		c.Measure("publisher_selection", time.Duration(i)*time.Millisecond)
	}
	c.mu.Lock()
	before := append([]float64(nil), c.samples["publisher_selection"]...)
	c.mu.Unlock()
	s := c.Snapshot()
	h := s.Latencies["publisher_selection"]
	if h.Count != 128 || h.Mean != 32.5 || h.P50 != 32 || h.P95 != 61 || h.P99 != 64 || h.Maximum != 64 || h.SessionMaximum != 128 {
		t.Fatal("metric window changed", h)
	}
	c.mu.Lock()
	same := reflect.DeepEqual(before, c.samples["publisher_selection"])
	c.mu.Unlock()
	if !same {
		t.Fatal("snapshot changed chronological ring")
	}
	c.Measure("publisher_selection", 200*time.Millisecond)
	if s.Latencies["publisher_selection"] != h || s.Counters["timing_publisher_selection_count"] != 128 {
		t.Fatal("later observations changed a returned snapshot")
	}
	if next := c.Snapshot().Latencies["publisher_selection"]; next.Count != 129 || next.Maximum != 200 || next.SessionMaximum != 200 {
		t.Fatal(next)
	}
}

func TestConcurrentSnapshotsAndMeasurementsRetainAllCounts(t *testing.T) {
	c := controller(t, "concurrent-snapshots", testPolicy())
	var wg sync.WaitGroup
	for j := 0; j < 4; j++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				c.Measure("native_stage_identity", time.Duration(i+1)*time.Microsecond)
			}
		}()
	}
	for i := 0; i < 20; i++ {
		s := c.Snapshot()
		if h, ok := s.Latencies["native_stage_identity"]; ok && (h.P50 > h.P95 || h.P95 > h.P99 || h.P99 > h.Maximum || h.Maximum > h.SessionMaximum) {
			t.Fatal("inconsistent window", h)
		}
	}
	wg.Wait()
	s := c.Snapshot()
	if s.Latencies["native_stage_identity"].Count != 4000 || s.Counters["timing_native_stage_identity_count"] != 4000 {
		t.Fatal("lost observation", s.Latencies["native_stage_identity"])
	}
}
