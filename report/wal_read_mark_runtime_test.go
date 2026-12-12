package report

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
)

func TestMaintainedWALCrashPreservesAcknowledgedRecords(t *testing.T) {
	const variable = "DELVER_WAL_CRASH_TEST_PATH"
	if path := os.Getenv(variable); path != "" {
		s, err := OpenForMaintenance(path, false)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 40; i++ {
			if err = s.ImportRecords(context.Background(), []SavedRecord{markRecord(i)}); err != nil {
				t.Fatal(err)
			}
			if i%8 == 0 {
				if _, err = s.MaintainWAL(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		}
		if s.CommitPerformance()["report_wal_read_mark_active"] != 1 {
			t.Fatal("missing crash-time mark")
		}
		if err = os.WriteFile(path+".ready", nil, 0600); err != nil {
			t.Fatal(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	path := filepath.Join(t.TempDir(), "report.sqlite")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(executable, "-test.run=^TestMaintainedWALCrashPreservesAcknowledgedRecords$")
	child.Env = append(os.Environ(), variable+"="+path)
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill() }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err = os.Stat(path + ".ready"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not finish durable commits")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err = child.Wait(); err == nil {
		t.Fatal("expected killed process")
	}
	s, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM saved_records").Scan(&count); err != nil || count != 40 {
		t.Fatal(count, err)
	}
	var check string
	if err = s.db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		t.Fatal(check, err)
	}
}

func markRecord(i int) SavedRecord {
	return SavedRecord{Key: fmt.Sprint(i), URI: fmt.Sprintf("http://safe.test/%d", i), Host: "safe.test", Timestamp: int64(i), Status: 200, Outcome: "success"}
}

func TestMaintainedWALReadMarkKeepsExplicitBarrierAndClose(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "report.sqlite")
	s, err := OpenForMaintenance(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.walPrefixCapable {
		t.Fatal("requires declared bundled SQLite with NOOP checkpoint support")
	}
	other, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ImportRecords(ctx, []SavedRecord{markRecord(1)}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MaintainWAL(ctx); err != nil {
		t.Fatal(err)
	}
	if s.CommitPerformance()["report_wal_read_mark_active"] != 1 {
		t.Fatal("read mark missing")
	}
	if err = other.Close(); err != nil {
		t.Fatal(err)
	}
	if s.CommitPerformance()["report_wal_read_mark_active"] != 1 {
		t.Fatal("unrelated handle closed owner's mark")
	}
	if err = s.ImportRecords(ctx, []SavedRecord{markRecord(2)}); err != nil {
		t.Fatal(err)
	}
	partial, err := s.MaintainWAL(ctx)
	if err != nil || partial.Applied >= partial.Frames {
		t.Fatal("not a prefix", partial, err)
	}
	full, err := s.CheckpointWAL(ctx)
	if err != nil || full.Applied != full.Frames || s.CommitPerformance()["report_wal_read_mark_active"] != 0 {
		t.Fatal("explicit barrier did not drain", full, err)
	}
	if err = s.ImportRecords(ctx, []SavedRecord{markRecord(3)}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MaintainWAL(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal("owner close retained a leased connection", err)
	}
	reopened, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var count int
	if err = reopened.db.QueryRow("SELECT count(*)FROM saved_records").Scan(&count); err != nil || count != 3 {
		t.Fatal(count, err)
	}
}

func TestMaintainedWALAllowsProtectionTruncation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	path := filepath.Join(root, "report.sqlite")
	s, err := OpenForMaintenance(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetProtection(policy)
	blocked := markRecord(1)
	blocked.URI = "http://blocked.test/"
	blocked.Host = "blocked.test"
	blocked.Title = "harmless synthetic title"
	if err = s.ImportRecords(ctx, []SavedRecord{blocked, markRecord(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MaintainWAL(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger(blocked.URI, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	matcher := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}})
	if err = s.PurgeMatchingHosts(ctx, matcher.MatchesDomain); err != nil {
		t.Fatal(err)
	}
	if err = s.VerifyPurged(ctx, nil, []protection.Target{{Site: "blocked.test"}}); err != nil {
		t.Fatal("read mark obstructed protection", err)
	}
	if s.CommitPerformance()["report_wal_read_mark_active"] != 0 {
		t.Fatal("purge left a read mark")
	}
	if st, err := os.Stat(path + "-wal"); err == nil && st.Size() != 0 {
		t.Fatal("old WAL retained after protection verification", st.Size())
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*)FROM saved_records").Scan(&count); err != nil || count != 1 {
		t.Fatal("unrelated records changed", count, err)
	}
}

func TestMaintainedWALBudgetAndCancellation(t *testing.T) {
	ctx := context.Background()
	s, err := OpenForMaintenance(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 80; i++ {
		if err = s.ImportRecords(ctx, []SavedRecord{markRecord(i)}); err != nil {
			t.Fatal(err)
		}
		r, err := s.maintainWAL(ctx, 128*(4096+24))
		if err != nil || r.Frames-r.Applied > 128 {
			t.Fatal(r, err)
		}
	}
	stats := s.CommitPerformance()
	if stats["report_wal_full_barriers"] == 0 || stats["report_wal_prefix_passes"] == 0 {
		t.Fatal("missing full/prefix cycles", stats)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.MaintainWAL(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = s.MaintainWAL(ctx); err != nil {
		t.Fatal("did not recover from cancellation", err)
	}
	// Older fixed system engines keep the ordinary checkpoint path.
	s.walPrefixCapable = false
	full, err := s.MaintainWAL(ctx)
	if err != nil || full.Frames != full.Applied {
		t.Fatal(full, err)
	}
}

func TestMaintainedWALRefreshCancellationReleasesConnection(t *testing.T) {
	ctx := context.Background()
	s, err := OpenForMaintenance(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.ImportRecords(ctx, []SavedRecord{markRecord(1)}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MaintainWAL(ctx); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	s.write.Lock()
	err = s.pinWALReadMarkLocked(canceled)
	s.write.Unlock()
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if s.CommitPerformance()["report_wal_read_mark_active"] != 0 {
		t.Fatal("canceled refresh retained connection")
	}
	if err = s.ImportRecords(ctx, []SavedRecord{markRecord(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MaintainWAL(ctx); err != nil {
		t.Fatal("connection was not reusable after cancellation", err)
	}
}
