package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

func TestReportRetirementBoundedDurableAndPreservesPendingPages(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	var last ReportEffect
	for i := 0; i < 130; i++ {
		last, err = s.CommitEffects(context.Background(), NativeEffects{Identity: fmt.Sprintf("input-%d", i), Work: []Work{{URL: fmt.Sprintf("http://site.test/%d", i), Origin: "http://site.test", Site: "site.test"}}, Edges: []report.URL{{URI: "http://site.test/"}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	cursor, n, err := s.RetireReportEffects(context.Background(), last.Sequence)
	if err != nil || n != 128 || cursor >= last.Sequence {
		t.Fatal(cursor, n, err)
	}
	if pending, _, _, _ := s.Counts(); pending != 130 {
		t.Fatal("report retirement lost pending URL work", pending)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	cursor, n, err = s.RetireReportEffects(context.Background(), last.Sequence)
	if err != nil || n != 2 || cursor != last.Sequence {
		t.Fatal(cursor, n, err)
	}
	rows, err := s.ReportEffects(context.Background(), 0, 128)
	if err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	// Already retired work must not issue another synchronous write.
	before := s.writesCount.Load()
	if _, removed, err := s.RetireReportEffects(context.Background(), last.Sequence); err != nil || removed != 0 || s.writesCount.Load() != before {
		t.Fatal("no-op retirement wrote", removed, err)
	}
	// A replay's input identity remains durable after its report payload retires.
	_, err = s.CommitEffects(context.Background(), NativeEffects{Identity: "input-0", Work: []Work{{URL: "http://site.test/0", Origin: "http://site.test", Site: "site.test"}}, Edges: []report.URL{{URI: "http://site.test/"}}})
	if err != nil {
		t.Fatal(err)
	}
	if pending, _, _, _ := s.Counts(); pending != 130 {
		t.Fatal("retirement broke replay identity", pending)
	}
	// Fresh work after retirement must preserve the newer format fence.
	if _, err = s.CommitEffects(context.Background(), NativeEffects{Identity: "after-retirement", Visited: []string{"http://site.test/"}}); err != nil {
		t.Fatal(err)
	}
	raw, closer, err := s.db.Get([]byte("format"))
	if err != nil {
		t.Fatal(err)
	}
	format := string(raw)
	closer.Close()
	if format != "resident-spine-4" {
		t.Fatal("ordinary write downgraded retirement fence", format)
	}
}
func TestReportRetirementCommitFailureKeepsProjectionInput(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	e, err := s.CommitEffects(context.Background(), NativeEffects{Identity: "input", Visited: []string{"http://site.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("controlled retirement sync failure")
	s.retireBatch = func(*pebble.Batch) error { return failure }
	if _, _, err = s.RetireReportEffects(context.Background(), e.Sequence); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	rows, err := s.ReportEffects(context.Background(), 0, 128)
	if err != nil || len(rows) != 1 {
		t.Fatal("failed retirement deleted source input", len(rows), err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if cursor, removed, err := s.RetireReportEffects(context.Background(), e.Sequence); err != nil || removed != 1 || cursor != e.Sequence {
		t.Fatal("retirement did not recover after failed sync", cursor, removed, err)
	}
}

func TestReportRetirementPriorityKeepsNormalWritesProgressing(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	blocked := make(chan spineResult, 1)
	go func() {
		blocked <- s.submit(context.Background(), spineRequest{apply: func(*spineView, *pebble.Batch) error {
			close(entered)
			<-release
			return nil
		}})
	}()
	<-entered
	var order []string
	makeRequest := func(name string, retire bool) spineRequest {
		return spineRequest{ctx: context.Background(), retire: retire, done: make(chan spineResult, 1), apply: func(*spineView, *pebble.Batch) error {
			order = append(order, name)
			return nil
		}}
	}
	n1, n2 := makeRequest("work-1", false), makeRequest("work-2", false)
	m1, m2 := makeRequest("retire-1", true), makeRequest("retire-2", true)
	first := m1.apply
	m1.apply = func(v *spineView, b *pebble.Batch) error {
		s.retirements <- m2
		return first(v, b)
	}
	s.writes <- n1
	s.writes <- n2
	s.retirements <- m1
	close(release)
	for _, done := range []chan spineResult{blocked, m1.done, n1.done, m2.done, n2.done} {
		if result := <-done; result.err != nil {
			t.Fatal(result.err)
		}
	}
	if fmt.Sprint(order) != "[retire-1 work-1 retire-2 work-2]" {
		t.Fatal("unfair shard mailbox order", order)
	}
}
