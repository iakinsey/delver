package frontier

import (
	"context"
	"errors"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"testing"
	"time"
)

type projectionTimingWriter struct{ fn func() error }

func (w projectionTimingWriter) RepeatedPages([]repetition.Update) error { return w.fn() }
func TestProjectionMeasurementsSeparateReportAndCheckpointWait(t *testing.T) {
	s := repeatedTestStore(t, repetition.Default())
	if err := s.update(func(tx *badger.Txn) error { return s.enqueueRepeatedProjection(tx, repetition.Update{}) }); err != nil {
		t.Fatal(err)
	}
	measurements := map[string]time.Duration{}
	writer := projectionTimingWriter{fn: func() error {
		time.Sleep(15 * time.Millisecond)
		// Reproduce a family mutation owning the EXISTING writer while reporting
		// finishes. Projection's checkpoint must attribute that wait explicitly.
		s.mu.Lock()
		go func() { time.Sleep(40 * time.Millisecond); s.mu.Unlock() }()
		return nil
	}}
	started := time.Now()
	err := s.FlushRepeatedMeasured(context.Background(), writer, func(name string, d time.Duration) { measurements[name] = d })
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	if measurements["publisher_projection_report"] < 10*time.Millisecond || measurements["publisher_projection_checkpoint_wait"] < 25*time.Millisecond {
		t.Fatal("wait hidden or mislabeled", measurements)
	}
	total := time.Duration(0)
	for _, name := range []string{"publisher_projection_read", "publisher_projection_report", "publisher_projection_checkpoint_wait", "publisher_projection_checkpoint_commit"} {
		d, ok := measurements[name]
		if !ok {
			t.Fatal("missing phase", name)
		}
		total += d
	}
	if total > elapsed+time.Millisecond || total < elapsed/2 {
		t.Fatal("overlapping or unaccounted phase timings", total, elapsed, measurements)
	}
	if measurements["publisher_projection_decode"] > measurements["publisher_projection_read"] {
		t.Fatal("decode exceeds enclosing read")
	}
}
func TestProjectionMeasurementFailureDoesNotAcknowledge(t *testing.T) {
	s := repeatedTestStore(t, repetition.Default())
	if err := s.update(func(tx *badger.Txn) error { return s.enqueueRepeatedProjection(tx, repetition.Update{}) }); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("controlled projection failure")
	observed := map[string]bool{}
	err := s.FlushRepeatedMeasured(context.Background(), projectionTimingWriter{fn: func() error { return failure }}, func(name string, _ time.Duration) { observed[name] = true })
	if !errors.Is(err, failure) || observed["publisher_projection_checkpoint_commit"] {
		t.Fatal("failed projection acknowledged", err, observed)
	}
	var projected int64
	if err = s.view(func(tx *badger.Txn) error { return repeatedRead(tx, "repeated/projected", &projected) }); err != nil {
		t.Fatal(err)
	}
	if projected != 0 {
		t.Fatal("checkpoint advanced after failure", projected)
	}
}
