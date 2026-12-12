package report

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestReportCheckpointModesKeepFullDurabilityOnEveryConnection(t *testing.T) {
	for _, managed := range []bool{false, true} {
		t.Run(map[bool]string{false: "automatic", true: "maintenance"}[managed], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "report.sqlite")
			opener, expected := Open, 1000
			if managed {
				opener, expected = OpenForMaintenance, 0
			}
			s, err := opener(path, false)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx := context.Background()
			var connections []*sql.Conn
			defer func() {
				for _, c := range connections {
					c.Close()
				}
			}()
			for i := 0; i < 4; i++ {
				c, err := s.db.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				connections = append(connections, c)
				var automatic, synchronous int
				if err := c.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&automatic); err != nil {
					t.Fatal(err)
				}
				if err := c.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
					t.Fatal(err)
				}
				if automatic != expected || synchronous != 2 {
					t.Fatal("checkpoint mode or FULL durability changed", automatic, synchronous)
				}
			}
			for _, c := range connections {
				c.Close()
			}
			connections = nil
			if err := s.Checkpoint(ctx, "controlled", "retained"); err != nil {
				t.Fatal(err)
			}
			result, err := s.CheckpointWAL(ctx)
			if err != nil || result.Busy != 0 || result.Frames != result.Applied {
				t.Fatal(result, err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := s.CheckpointWAL(cancelled); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(path, false)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			var value string
			if err := reopened.db.QueryRow("SELECT value FROM progress WHERE key='controlled'").Scan(&value); err != nil || value != "retained" {
				t.Fatal("checkpoint lost committed state", value, err)
			}
		})
	}
}
