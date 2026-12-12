package report

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// Prototype foundation only, not a runtime checkpoint policy. A read mark can
// bound a PASSIVE checkpoint to an older committed prefix while FULL commits
// remain visible and durable in WAL. A final reader gap must still drain it.
func TestWALReadMarkAllowsPrefixCheckpointWithoutBlockingWrites(t *testing.T) {
	ctx := context.Background()
	s, err := OpenForMaintenance(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pin, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	begin := func() {
		t.Helper()
		if _, err := pin.ExecContext(ctx, "BEGIN"); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := pin.QueryRowContext(ctx, "SELECT known FROM meta WHERE id=1").Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	begin()
	defer pin.ExecContext(ctx, "ROLLBACK")
	var lastApplied int64
	for i := 0; i < 8; i++ {
		r := SavedRecord{Key: fmt.Sprint(i), URI: fmt.Sprintf("http://safe.test/%d", i), Host: "safe.test", Timestamp: int64(i), Status: 200, Outcome: "success"}
		if err := s.ImportRecords(ctx, []SavedRecord{r}); err != nil {
			t.Fatal(err)
		}
		result, err := s.CheckpointWAL(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Busy != 0 || result.Applied >= result.Frames || result.Applied < lastApplied {
			t.Fatal("prefix was not retained", i, result, lastApplied)
		}
		if i > 0 && result.Applied == lastApplied {
			t.Fatal("checkpoint debt not advancing", i, result)
		}
		lastApplied = result.Applied
		// Refresh while the ordinary writer is excluded: a writer cannot reset WAL
		// in the gap between releasing the old mark and acquiring the next one.
		s.write.Lock()
		_, err = pin.ExecContext(ctx, "ROLLBACK")
		if err != nil {
			s.write.Unlock()
			t.Fatal(err)
		}
		begin()
		s.write.Unlock()
	}
	if _, err := pin.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := s.CheckpointWAL(ctx)
	if err != nil || result.Busy != 0 || result.Applied != result.Frames {
		t.Fatal("reader gap did not drain WAL", result, err)
	}
	var synchronous, count int
	if err = s.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil || synchronous != 2 {
		t.Fatal("FULL commit durability changed", synchronous, err)
	}
	if err = s.db.QueryRow("SELECT count(*)FROM saved_records").Scan(&count); err != nil || count != 8 {
		t.Fatal("writes were blocked or lost", count, err)
	}
}
