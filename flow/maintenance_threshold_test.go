package flow

import (
	"context"
	"testing"
	"time"
)

func TestExact250ThresholdSurvivesRingWrap(t *testing.T) {
	p := Default()
	p.MetricsSamples = 16
	c, err := New(context.Background(), t.Name(), p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i := 0; i < 1000; i++ {
		c.Measure("frontier_maintenance_pass", 250*time.Millisecond)
	}
	for i := 0; i < 10; i++ {
		c.Measure("frontier_maintenance_pass", 250*time.Millisecond+time.Nanosecond)
	}
	c.Measure("publisher_selection", time.Millisecond)
	zero := c.Snapshot()
	if _, ok := zero.Counters["timing_publisher_selection_over_250ms"]; !ok {
		t.Fatal("zero threshold not exposed")
	}
	s := c.Snapshot()
	if s.Counters["timing_frontier_maintenance_pass_over_250ms"] != 10 || s.Counters["timing_frontier_maintenance_pass_count"] != 1010 {
		t.Fatal(s.Counters)
	}
	if !incrementedCounter("timing_frontier_maintenance_pass_over_250ms") {
		t.Fatal("250ms threshold cannot be restored")
	}
}
