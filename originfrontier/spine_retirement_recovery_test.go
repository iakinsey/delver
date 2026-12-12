package originfrontier

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

func TestLostDisposableRetirementReplaysWithoutLosingDurableWorkOrResults(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "source"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	work := []Work{{URL: "http://site.test/page", Origin: "http://site.test", Site: "site.test"}}
	input := NativeEffects{Identity: "delivery", Work: work, Edges: []report.URL{{URI: work[0].URL}}}
	event, err := s.CommitEffects(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	receiverPath := filepath.Join(root, "receiver.sqlite")
	receiver, err := report.Open(receiverPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { receiver.Close() }()
	receiver.SetProtection(policy)
	if err = receiver.Discover(ctx, event.Edges); err != nil {
		t.Fatal(err)
	}
	if _, err = receiver.ApplyRepeatedSource(ctx, "owner", 0, int64(event.Sequence), nil); err != nil {
		t.Fatal(err)
	}
	if err = receiver.Close(); err != nil {
		t.Fatal(err)
	}
	receiver, err = report.Open(receiverPath, false)
	if err != nil {
		t.Fatal(err)
	}
	receiver.SetProtection(policy)
	checkpoint, err := receiver.RepeatedSourceCheckpoint(ctx, "owner")
	if err != nil || checkpoint != int64(event.Sequence) {
		t.Fatal(checkpoint, err)
	}
	// Owner-controlled checkpoint of the fully durable source before GC. Reopen
	// this prefix to model loss of disposable cleanup, never loss of a work commit.
	beforeGC := filepath.Join(root, "last-synced-source")
	if err = s.db.Checkpoint(beforeGC, pebble.WithFlushedWAL()); err != nil {
		t.Fatal(err)
	}
	syncs := s.syncCommits.Load()
	if _, removed, err := s.RetireReportEffects(ctx, uint64(checkpoint)); err != nil || removed != 1 {
		t.Fatal(removed, err)
	}
	if s.syncCommits.Load() != syncs || s.retirementCommits.Load() != 1 {
		t.Fatal("GC added an authoritative sync", s.WriteMetrics())
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(beforeGC, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.ReportEffects(ctx, 0, 128)
	if err != nil || len(old) != 1 {
		t.Fatal("expected lost cleanup prefix", len(old), err)
	}
	// The receiver's durable watermark prevents projection replay even when the
	// physical source input is present again. Its GC can simply run again.
	remaining, err := s.ReportEffects(ctx, uint64(checkpoint), 128)
	if err != nil || len(remaining) != 0 {
		t.Fatal("projected event replayed", len(remaining), err)
	}
	if _, removed, err := s.RetireReportEffects(ctx, uint64(checkpoint)); err != nil || removed != 1 {
		t.Fatal(removed, err)
	}
	beforeReplay := s.writesCount.Load()
	if _, err = s.CommitEffects(ctx, input); err != nil {
		t.Fatal(err)
	}
	if s.writesCount.Load() != beforeReplay {
		t.Fatal("replay wrote after recovered GC")
	}
	pending, completed, _, _ := s.Counts()
	if pending != 1 || completed != 0 {
		t.Fatal("GC recovery changed work", pending, completed)
	}
	frame, err := s.Frame(ctx, event.Pages[0])
	if err != nil || !reflect.DeepEqual(frame.Work, work) {
		t.Fatal("pending work changed", err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 1 {
		t.Fatal("receiver result changed", counts, err)
	}
	// A later authoritative commit remains synchronous; the GC path cannot turn
	// URL work into disposable writes.
	normalBefore := s.syncCommits.Load()
	if _, err = s.Append(ctx, "later", []Work{{URL: "http://site.test/later", Origin: "http://site.test", Site: "site.test"}}); err != nil {
		t.Fatal(err)
	}
	if s.syncCommits.Load() != normalBefore+1 {
		t.Fatal("normal work did not sync")
	}
}
