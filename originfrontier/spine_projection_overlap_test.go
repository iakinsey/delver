package originfrontier

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"errors"
	"github.com/iakinsey/delver/report"
	"github.com/mattn/go-sqlite3"
)

func TestSpineProjectionRetiresOnlyPriorDurablePrefixWhileReceiverWaits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "source"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	path := filepath.Join(root, "report.sqlite")
	receiver, err := report.Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	first, err := s.CommitEffects(ctx, NativeEffects{Identity: "first", Visited: []string{"http://a.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	updates, through, err := s.ReadReportSource(ctx, 0, 128)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = receiver.ApplyReportSource(ctx, "owner", 0, int64(through), updates); err != nil {
		t.Fatal(err)
	}
	second, err := s.CommitEffects(ctx, NativeEffects{Identity: "second", Visited: []string{"http://b.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	done := make(chan error, 1)
	go func() {
		_, err := ProjectReportSourcesPass(ctx, receiver, []SpineReportSource{{Store: s, Source: "owner"}})
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		cursor, err := s.ReportRetirementCursor(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if cursor == first.Sequence {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("prior durable prefix waited on next receiver transaction")
		}
		time.Sleep(time.Millisecond)
	}
	remaining, err := s.ReportEffects(ctx, 0, 128)
	if err != nil || len(remaining) != 1 || remaining[0].Sequence != second.Sequence {
		t.Fatal("unacknowledged input retired", remaining, err)
	}
	if _, err = conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		// SQLite may reject a deferred read-to-write upgrade immediately while
		// the external writer owns the lock. The next pass must replay safely.
		var busy sqlite3.Error
		if !errors.As(err, &busy) || busy.Code != sqlite3.ErrBusy {
			t.Fatal(err)
		}
	}
	var debt uint64 = 1
	for i := 0; i < 2 && debt > 0; i++ {
		debt, err = ProjectReportSourcesPass(ctx, receiver, []SpineReportSource{{Store: s, Source: "owner"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if debt != 0 {
		t.Fatal(debt)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Visited != 2 {
		t.Fatal(counts, err)
	}
}
