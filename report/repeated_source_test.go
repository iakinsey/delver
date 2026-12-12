package report

import (
	"context"
	"database/sql"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
	"time"
)

func sourceUpdate(seq int64, id string, sites int) repetition.Update {
	return repetition.Update{Revision: seq, Epoch: "epoch", Families: []repetition.Family{{ID: id, Epoch: "epoch", Confirmed: true, Sites: sites, Representative: "http://fixture.test/"}}}
}
func TestRepeatedSourcesHaveIndependentDurableWatermarks(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "report.sqlite")
	s, err := Open(path, false)
	require.NoError(t, err)
	defer func() { s.Close() }()
	require.NoError(t, s.RepeatedPages([]repetition.Update{sourceUpdate(1000, "legacy", 3)}))
	seq, err := s.ApplyRepeatedSource(ctx, "shard-a", 0, 1, []repetition.Update{sourceUpdate(1, "a", 4)})
	require.NoError(t, err)
	require.EqualValues(t, 1, seq)
	seq, err = s.ApplyRepeatedSource(ctx, "shard-b", 0, 1, []repetition.Update{sourceUpdate(1, "b", 5)})
	require.NoError(t, err)
	require.EqualValues(t, 1, seq)
	_, err = s.ApplyRepeatedSource(ctx, "shard-a", 0, 1, []repetition.Update{sourceUpdate(1, "a", 999)})
	require.NoError(t, err)
	var payload string
	require.NoError(t, s.db.QueryRow(`SELECT payload FROM repeated_families WHERE id='a'`).Scan(&payload))
	require.Contains(t, payload, `"sites":4`)
	_, err = s.ApplyRepeatedSource(ctx, "shard-a", 2, 3, []repetition.Update{sourceUpdate(3, "missing", 1)})
	require.Error(t, err)
	require.Error(t, s.RepeatedPages([]repetition.Update{sourceUpdate(2000, "legacy-after-native", 3)}))
	require.NoError(t, s.Close())
	s, err = Open(path, false)
	require.NoError(t, err)
	seq, err = s.RepeatedSourceCheckpoint(ctx, "shard-a")
	require.NoError(t, err)
	require.EqualValues(t, 1, seq)
	// A purged gap still advances the receiving checkpoint durably.
	seq, err = s.ApplyRepeatedSource(ctx, "shard-a", 1, 7, nil)
	require.NoError(t, err)
	require.EqualValues(t, 7, seq)
}
func TestRepeatedSourceRowsAndCheckpointRollbackTogether(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	_, err = s.db.Exec(`CREATE TRIGGER fail_native BEFORE INSERT ON repeated_families WHEN NEW.id='fail' BEGIN SELECT RAISE(ABORT,'controlled projection failure'); END`)
	require.NoError(t, err)
	_, err = s.ApplyRepeatedSource(ctx, "source", 0, 2, []repetition.Update{sourceUpdate(1, "first", 3), sourceUpdate(2, "fail", 4)})
	require.Error(t, err)
	seq, err := s.RepeatedSourceCheckpoint(ctx, "source")
	require.NoError(t, err)
	require.Zero(t, seq)
	var count int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM repeated_families`).Scan(&count))
	require.Zero(t, count)
}
func TestRepeatedSourceSurvivesCoalescedNeighborRollback(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	_, err = s.db.Exec(`CREATE TRIGGER fail_native BEFORE INSERT ON repeated_families WHEN NEW.id='fail' BEGIN SELECT RAISE(ABORT,'controlled projection failure'); END`)
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() { first <- s.coalesced(ctx, func(*sql.Tx) error { close(entered); <-release; return nil }) }()
	<-entered
	done := make(chan error, 2)
	go func() {
		_, err := s.ApplyRepeatedSource(ctx, "a", 0, 1, []repetition.Update{sourceUpdate(1, "good", 3)})
		done <- err
	}()
	go func() {
		_, err := s.ApplyRepeatedSource(ctx, "b", 0, 1, []repetition.Update{sourceUpdate(1, "fail", 3)})
		done <- err
	}()
	deadline := time.Now().Add(3 * time.Second)
	queued := 0
	for time.Now().Before(deadline) {
		s.writer.waiting.Lock()
		queued = len(s.writer.waiting.jobs)
		s.writer.waiting.Unlock()
		if queued == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	require.Equal(t, 2, queued)
	require.NoError(t, <-first)
	failures := 0
	for n := 0; n < 2; n++ {
		if <-done != nil {
			failures++
		}
	}
	require.Equal(t, 1, failures)
	seq, err := s.RepeatedSourceCheckpoint(ctx, "a")
	require.NoError(t, err)
	require.EqualValues(t, 1, seq)
	var count int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM repeated_families WHERE id='good'`).Scan(&count))
	require.Equal(t, 1, count)
}

func TestRepeatedSourceUnchangedRowsAvoidRewriteAndStillAdvance(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	_, err = s.db.Exec(`CREATE TABLE source_writes(n INTEGER NOT NULL);INSERT INTO source_writes VALUES(0);CREATE TRIGGER count_family_rewrite AFTER UPDATE ON repeated_families BEGIN UPDATE source_writes SET n=n+1; END`)
	require.NoError(t, err)
	_, err = s.ApplyRepeatedSource(ctx, "source", 0, 1, []repetition.Update{sourceUpdate(1, "family", 3)})
	require.NoError(t, err)
	_, err = s.ApplyRepeatedSource(ctx, "source", 1, 2, []repetition.Update{sourceUpdate(2, "family", 3)})
	require.NoError(t, err)
	var writes int
	require.NoError(t, s.db.QueryRow(`SELECT n FROM source_writes`).Scan(&writes))
	require.Zero(t, writes)
	seq, err := s.RepeatedSourceCheckpoint(ctx, "source")
	require.NoError(t, err)
	require.EqualValues(t, 2, seq)
	_, err = s.ApplyRepeatedSource(ctx, "source", 2, 3, []repetition.Update{sourceUpdate(3, "family", 4)})
	require.NoError(t, err)
	require.NoError(t, s.db.QueryRow(`SELECT n FROM source_writes`).Scan(&writes))
	require.Equal(t, 1, writes)
}

func TestRepeatedSourceProtectionAndCancelledWriteDoNotResurrect(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	s.SetProtection(policy)
	_, err = policy.Trigger("http://fixture.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	cursor, err := s.ApplyRepeatedSource(ctx, "source", 0, 1, []repetition.Update{sourceUpdate(1, "blocked", 3)})
	require.NoError(t, err)
	require.EqualValues(t, 1, cursor)
	var count int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM repeated_families`).Scan(&count))
	require.Zero(t, count)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.ApplyRepeatedSource(cancelled, "source", 1, 2, nil)
	require.Error(t, err)
	cursor, err = s.RepeatedSourceCheckpoint(ctx, "source")
	require.NoError(t, err)
	require.EqualValues(t, 1, cursor)
}
