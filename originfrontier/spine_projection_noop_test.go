package originfrontier

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/report"
)

// SQLite's writer is unavailable, but WAL readers can still inspect the
// receiving checkpoint. An unchanged source must never request a write.
func TestSpineUnchangedProjectionDoesNotTakeReportWriter(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, e := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	path := filepath.Join(root, "report.sqlite")
	receiver, e := report.Open(path, false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	other, e := sql.Open("sqlite3", path)
	if e != nil {
		t.Fatal(e)
	}
	defer other.Close()
	conn, e := other.Conn(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	if _, e = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); e != nil {
		t.Fatal(e)
	}
	released := false
	release := func() {
		if !released {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
			released = true
		}
	}
	defer release()
	// Do not launch another Response writer here: its read-before-write
	// transaction can correctly return SQLITE_BUSY immediately, so polling for
	// an occupied connection does not establish a held report transaction.
	result := make(chan error, 1)
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	go func() {
		debt, e := ProjectReportSourcesPass(bounded, receiver, []SpineReportSource{{Store: s, Source: "quiet-owner"}})
		if e == nil && debt != 0 {
			e = context.DeadlineExceeded
		}
		result <- e
	}()
	var projectionErr error
	select {
	case projectionErr = <-result:
	case <-time.After(time.Second):
		projectionErr = context.DeadlineExceeded
	}
	release()
	if projectionErr != nil {
		t.Fatal("unchanged projection waited on the report writer", projectionErr)
	}
	if s.projectionNoopPasses.Load() != 1 {
		t.Fatal("unchanged prefix was not recognized")
	}
	if s.projectionReceiverCalls.Load() != 0 {
		t.Fatal("unchanged prefix entered the report write path")
	}
	if _, e = ProjectReportSourcesPass(ctx, receiver, []SpineReportSource{{Store: s, Source: "quiet-owner"}, {Store: s, Source: "quiet-owner"}}); e == nil {
		t.Fatal("noop path accepted duplicate sources")
	}
}
