package report

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Cancellation may race a successful completion. It must never interrupt the
// next statement after the same physical connection returns to the pool.
func TestCancelledStatementCannotInterruptReusedConnection(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.db.SetMaxOpenConns(1)
	s.db.SetMaxIdleConns(1)
	type call struct{ entered, release chan struct{} }
	var active atomic.Pointer[call]
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Raw(func(raw interface{}) error {
		return raw.(*sqlite3.SQLiteConn).RegisterFunc("controlled_pause", func() int {
			current := active.Load()
			close(current.entered)
			<-current.release
			return 1
		}, false)
	})
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 32; i++ {
		current := &call{make(chan struct{}), make(chan struct{})}
		active.Store(current)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := s.db.ExecContext(ctx, `SELECT controlled_pause()`); done <- err }()
		select {
		case <-current.entered:
		case <-time.After(5 * time.Second):
			cancel()
			close(current.release)
			t.Fatal("statement did not enter controlled function")
		}
		cancel()
		close(current.release)
		select {
		case err := <-done:
			var sqliteError sqlite3.Error
			if err != nil && !errors.Is(err, context.Canceled) && !(errors.As(err, &sqliteError) && sqliteError.Code == sqlite3.ErrInterrupt) {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancelled statement did not settle")
		}
		var value int
		if err := s.db.QueryRowContext(context.Background(), `SELECT 42`).Scan(&value); err != nil || value != 42 {
			t.Fatal("late cancellation poisoned the reused connection", i, value, err)
		}
	}
}
