package report

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	sqlite3 "github.com/mattn/go-sqlite3"
)

const maintenanceDriver = "sqlite3-report-maintenance"

func init() {
	sql.Register(maintenanceDriver, &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
		_, err := c.Exec("PRAGMA wal_autocheckpoint=0", nil)
		return err
	}})
}

// OpenForMaintenance retains FULL synchronous commits but delegates WAL
// checkpointing to the caller's maintenance worker. Ordinary and custom report
// users must keep using Open unless they provide that worker.
func OpenForMaintenance(path string, partial bool) (*Store, error) {
	s, err := openReport(path, partial, maintenanceDriver)
	if err != nil {
		return nil, err
	}
	var version string
	if err = s.db.QueryRow("SELECT sqlite_version()").Scan(&version); err != nil {
		s.Close()
		return nil, err
	}
	parts := strings.Split(version, ".")
	if len(parts) >= 2 {
		major, _ := strconv.Atoi(parts[0])
		minor, _ := strconv.Atoi(parts[1])
		s.walPrefixCapable = major > 3 || major == 3 && minor >= 53
	}
	if err = s.db.QueryRow("PRAGMA page_size").Scan(&s.walPageSize); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

type WALCheckpoint struct {
	Busy, Frames, Applied int64
}

// CheckpointWAL includes the existing writer wait and SQLite IO. It does not
// acknowledge source events or relax the durability of their commits.
func (s *Store) CheckpointWAL(ctx context.Context) (WALCheckpoint, error) {
	var result WALCheckpoint
	s.write.Lock()
	defer s.write.Unlock()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := s.releaseWALReadMarkLocked(); err != nil {
		return result, err
	}
	result, err := s.walCheckpointQueryLocked(ctx, "PASSIVE")
	if err == nil {
		s.writer.checkpointUnapplied.Store(max(int64(0), result.Frames-result.Applied))
	}
	return result, err
}
