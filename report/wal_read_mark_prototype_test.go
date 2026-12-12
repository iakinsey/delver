package report

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// Screening implementation only; not compiled into the application. Runtime
// integration must share ownership, release marks on Close/protection truncation,
// and keep physical WAL bounded before this policy can be promoted.
type walReadMarkPrototype struct {
	conn      *sql.Conn
	frame     int64
	maxFrames int64
}

func checkpointPrototypeQuery(ctx context.Context, s *Store, mode string) (WALCheckpoint, error) {
	var r WALCheckpoint
	err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&r.Busy, &r.Frames, &r.Applied)
	return r, err
}
func (p *walReadMarkPrototype) close() error {
	if p.conn == nil {
		return nil
	}
	_, err := p.conn.ExecContext(context.Background(), "ROLLBACK")
	err = errors.Join(err, p.conn.Close())
	p.conn = nil
	p.frame = 0
	return err
}
func (p *walReadMarkPrototype) pin(ctx context.Context, s *Store) error {
	if p.conn != nil {
		if _, err := p.conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			return err
		}
	} else {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			return err
		}
		p.conn = conn
	}
	if _, err := p.conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	var n int
	if err := p.conn.QueryRowContext(ctx, "SELECT known FROM meta WHERE id=1").Scan(&n); err != nil {
		return err
	}
	// A second status read can overestimate the read mark if an external writer
	// raced it. That only postpones the next pass; it cannot copy past the mark.
	r, err := checkpointPrototypeQuery(ctx, s, "NOOP")
	if err != nil {
		return err
	}
	p.frame = r.Frames
	return nil
}
func (p *walReadMarkPrototype) pass(ctx context.Context, s *Store) (WALCheckpoint, error) {
	s.write.Lock()
	defer s.write.Unlock()
	if p.maxFrames <= 0 {
		return WALCheckpoint{}, errors.New("positive frame budget required")
	}
	current, err := checkpointPrototypeQuery(ctx, s, "NOOP")
	if err != nil {
		return current, err
	}
	if current.Frames < 0 {
		return current, nil
	}
	if current.Frames >= p.maxFrames {
		if err := p.close(); err != nil {
			return current, err
		}
		return checkpointPrototypeQuery(ctx, s, "PASSIVE")
	}
	if p.conn == nil {
		if current.Applied == current.Frames {
			return current, nil
		}
		return current, p.pin(ctx, s)
	}
	if current.Frames < p.frame {
		return current, errors.New("WAL reset while a read mark was held")
	}
	if current.Frames == p.frame {
		return current, nil
	}
	result, err := checkpointPrototypeQuery(ctx, s, "PASSIVE")
	if err != nil {
		return result, err
	}
	if err = p.pin(ctx, s); err != nil {
		return result, err
	}
	return result, nil
}

func TestWALReadMarkPrototypeBoundsDebtAndDrains(t *testing.T) {
	ctx := context.Background()
	s, err := OpenForMaintenance(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := &walReadMarkPrototype{maxFrames: 128}
	defer p.close()
	partial, full := false, false
	for i := 0; i < 80; i++ {
		r := SavedRecord{Key: fmt.Sprint(i), URI: fmt.Sprintf("http://safe.test/%d", i), Host: "safe.test", Timestamp: int64(i), Status: 200, Outcome: "success"}
		if err := s.ImportRecords(ctx, []SavedRecord{r}); err != nil {
			t.Fatal(err)
		}
		state, err := p.pass(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		partial = partial || state.Applied > 0 && state.Applied < state.Frames
		full = full || state.Frames > 0 && state.Applied == state.Frames
		if state.Frames-state.Applied > 128 {
			t.Fatal("unbounded unapplied work", state)
		}
	}
	if !partial || !full {
		t.Fatal("missing partial/full coverage", partial, full)
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	state, err := s.CheckpointWAL(ctx)
	if err != nil || state.Applied != state.Frames {
		t.Fatal("final checkpoint incomplete", state, err)
	}
	var count, synchronous int
	if err = s.db.QueryRow("SELECT count(*)FROM saved_records").Scan(&count); err != nil || count != 80 {
		t.Fatal(count, err)
	}
	if err = s.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil || synchronous != 2 {
		t.Fatal("durability weakened", synchronous, err)
	}
}
