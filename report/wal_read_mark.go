package report

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const reportWALPrefixBudget = 128 << 20

type walReadMark struct {
	conn  *sql.Conn
	owner *sql.DB
	frame int64
}

// Called under the existing per-ledger writer. Explicit barriers, protection
// truncation and the owning handle's Close release the same mark.
func (s *Store) releaseWALReadMarkLocked() error {
	mark := s.writer.checkpointMark
	if mark == nil {
		return nil
	}
	s.writer.checkpointMark = nil
	s.writer.checkpointMarkActive.Store(0)
	_, err := mark.conn.ExecContext(context.Background(), "ROLLBACK")
	return errors.Join(err, mark.conn.Close())
}
func (s *Store) pinWALReadMarkLocked(ctx context.Context) (err error) {
	mark := s.writer.checkpointMark
	if mark == nil {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			return err
		}
		mark = &walReadMark{conn: conn, owner: s.db}
		s.writer.checkpointMark = mark
	} else {
		if _, err = mark.conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			_ = s.releaseWALReadMarkLocked()
			return err
		}
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.releaseWALReadMarkLocked())
		}
	}()
	if _, err = mark.conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	var known int64
	if err = mark.conn.QueryRowContext(ctx, "SELECT known FROM meta WHERE id=1").Scan(&known); err != nil {
		return err
	}
	// Other raw SQLite writers can only make this status newer than our mark.
	// That conservative estimate postpones work rather than copying too far.
	status, e := s.walCheckpointQueryLocked(ctx, "NOOP")
	if e != nil {
		return e
	}
	mark.frame = status.Frames
	s.writer.checkpointMarkActive.Store(1)
	return nil
}
func (s *Store) walCheckpointQueryLocked(ctx context.Context, mode string) (WALCheckpoint, error) {
	var result WALCheckpoint
	err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&result.Busy, &result.Frames, &result.Applied)
	return result, err
}

// MaintainWAL copies a committed prefix using SQLite's ordinary read-mark
// semantics. Every write still commits with synchronous=FULL. Keeping the most
// recent prefix in WAL lets SQLite coalesce repeated database-page writes;
// an ordinary complete checkpoint provides a reader gap at the byte budget.
// No source ACK is delayed or weakened. CheckpointWAL remains the explicit full
// barrier. Callers without a maintenance worker must retain automatic mode.
func (s *Store) MaintainWAL(ctx context.Context) (WALCheckpoint, error) {
	return s.maintainWAL(ctx, reportWALPrefixBudget)
}
func (s *Store) maintainWAL(ctx context.Context, byteBudget int64) (WALCheckpoint, error) {
	if !s.walPrefixCapable {
		return s.CheckpointWAL(ctx)
	}
	if s.walPageSize < 512 || s.walPageSize > 65536 {
		return WALCheckpoint{}, errors.New("invalid WAL page size")
	}
	maxFrames := byteBudget / (s.walPageSize + 24)
	if maxFrames < 1 {
		return WALCheckpoint{}, fmt.Errorf("positive WAL frame budget required")
	}
	s.write.Lock()
	defer s.write.Unlock()
	if err := ctx.Err(); err != nil {
		return WALCheckpoint{}, err
	}
	current, err := s.walCheckpointQueryLocked(ctx, "NOOP")
	if err != nil {
		return current, err
	}
	s.writer.checkpointUnapplied.Store(max(int64(0), current.Frames-current.Applied))
	if current.Frames < 0 {
		return current, nil
	}
	if current.Frames == current.Applied {
		return current, s.releaseWALReadMarkLocked()
	}
	if current.Frames >= maxFrames {
		if err = s.releaseWALReadMarkLocked(); err != nil {
			return current, err
		}
		s.writer.checkpointFullBarriers.Add(1)
		result, err := s.walCheckpointQueryLocked(ctx, "PASSIVE")
		if err == nil {
			s.writer.checkpointUnapplied.Store(max(int64(0), result.Frames-result.Applied))
		}
		return result, err
	}
	mark := s.writer.checkpointMark
	if mark == nil {
		return current, s.pinWALReadMarkLocked(ctx)
	}
	if current.Frames < mark.frame {
		return current, errors.New("WAL reset while a maintenance read mark was held")
	}
	if current.Frames == mark.frame {
		return current, nil
	}
	result, err := s.walCheckpointQueryLocked(ctx, "PASSIVE")
	if err != nil {
		return result, err
	}
	s.writer.checkpointPrefixPasses.Add(1)
	s.writer.checkpointUnapplied.Store(max(int64(0), result.Frames-result.Applied))
	return result, s.pinWALReadMarkLocked(ctx)
}
