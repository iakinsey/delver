package report

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSavedRecordsMillion(t *testing.T) {
	if os.Getenv("DELVER_RECORDS_MILLION") != "1" {
		t.Skip("run make test-records-million")
	}
	s, err := Open(filepath.Join(t.TempDir(), "records.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	ctx := context.Background()
	started := time.Now()
	for start := 0; start < 1000000; start += 128 {
		records := make([]SavedRecord, 0, 128)
		for n := start; n < min(start+128, 1000000); n++ {
			records = append(records, SavedRecord{Key: fmt.Sprintf("%064d", n), URI: fmt.Sprintf("http://h%d.test/%d", n%1000, n), Host: fmt.Sprintf("h%d.test", n%1000), Timestamp: int64(n / 10), Status: 200, Outcome: "success", Title: "Synthetic record", ContentType: "text/html"})
		}
		require.NoError(t, s.ImportRecords(ctx, records))
	}
	t.Log("million metadata index", time.Since(started))
	for _, query := range []RecordQuery{{Limit: 50}, {Host: "h42.test", Limit: 50}, {Text: "Synthetic", Host: "h42.test", From: 50000, Limit: 50}, {Prefix: "http://h42.test/", Status: 200, Outcome: "success", Limit: 50}} {
		start := time.Now()
		rows, err := s.Records(ctx, query)
		require.NoError(t, err)
		require.Len(t, rows, 51)
		require.Less(t, time.Since(start), 5*time.Second)
		t.Log("query", query, time.Since(start))
	}
	rows, err := s.db.Query("EXPLAIN QUERY PLAN SELECT payload FROM saved_records WHERE host=? ORDER BY ts DESC,key DESC LIMIT 51", "h42.test")
	require.NoError(t, err)
	plan := ""
	for rows.Next() {
		var a, b, c int
		var detail string
		require.NoError(t, rows.Scan(&a, &b, &c, &detail))
		plan += detail
	}
	rows.Close()
	require.Contains(t, plan, "records_host_time")
	require.NoError(t, s.Close())
	s, err = Open(s.path, false)
	require.NoError(t, err)
	defer s.Close()
	records, err := s.Records(ctx, RecordQuery{Host: "h42.test"})
	require.NoError(t, err)
	require.Len(t, records, 51)
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	require.Less(t, m.HeapAlloc, uint64(512<<20))
	t.Log("live heap bytes", m.HeapAlloc)
	raw, err := os.ReadFile("/proc/self/status")
	require.NoError(t, err)
	var peakRSS uint64
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			fields := strings.Fields(line)
			peakRSS, err = strconv.ParseUint(fields[1], 10, 64)
			require.NoError(t, err)
			peakRSS *= 1024
		}
	}
	require.Greater(t, peakRSS, uint64(0))
	require.Less(t, peakRSS, uint64(2<<30))
	t.Log("peak RSS bytes", peakRSS)
}
