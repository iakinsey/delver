package report

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"strings"
	"testing"
)

func savedFixture(id, host string, ts int64, status int) message.CompositeAnalysis {
	return message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://" + host + "/page", RequestID: types.UUID(id), QueuedAt: ts * 1000000}, Timestamp: ts, HTTPCode: status, Success: status >= 200 && status < 400, ElapsedTimeMs: 12, BytesReceived: 400, BytesStored: 300, Header: map[string][]string{"Content-Type": {"text/html; charset=utf-8"}}}, Features: map[string]interface{}{"title": "Fixture title", "text": "DO NOT COPY PAGE BODY", "language": map[string]interface{}{"name": "English", "confidence": 1}}}
}
func TestSavedRecordsSearchAttemptsAndExactHost(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	for n := 0; n < 65; n++ {
		host := "a.test"
		status := 200
		if n%2 == 1 {
			host = "sub.a.test"
			status = 503
		}
		c := savedFixture(fmt.Sprint(n), host, int64(100+n), status)
		if status == 503 {
			c.Error = "Fixture timeout"
		}
		require.NoError(t, s.Response(ctx, c.URI, status))
		require.NoError(t, s.RecordDiscovery(ctx, fmt.Sprint(n), c, []URL{{URI: c.URI}}))
		require.NoError(t, s.ImportRecords(ctx, []SavedRecord{RecordFromAnalysis(fmt.Sprint(n), c)}))
	}
	records, err := s.Records(ctx, RecordQuery{Limit: 50})
	require.NoError(t, err)
	require.Len(t, records, 51)
	require.EqualValues(t, 164, records[0].Timestamp)
	next, err := s.Records(ctx, RecordQuery{Limit: 50, AfterTime: records[49].Timestamp, AfterKey: records[49].Key})
	require.NoError(t, err)
	require.Len(t, next, 15)
	filtered, err := s.Records(ctx, RecordQuery{Host: "http://SUB.A.TEST/", Outcome: "failed", Status: 503, Text: "Fixture timeout", Prefix: "http://sub.a.test/", From: 150, To: 160})
	require.NoError(t, err)
	require.Len(t, filtered, 5)
	report, err := s.HostReport(ctx, "a.test")
	require.NoError(t, err)
	require.EqualValues(t, 33, report.Attempts)
	require.EqualValues(t, 33, report.Successes)
	require.EqualValues(t, 1, report.Known)
	require.EqualValues(t, 1, report.Visited)
	require.Len(t, report.Titles, 1)
	b, err := json.Marshal(report)
	require.NoError(t, err)
	require.NotContains(t, string(b), "DO NOT COPY PAGE BODY")
	for _, q := range []RecordQuery{{Limit: 201}, {Limit: -1}, {Status: 99}, {Outcome: "other"}, {From: 100, To: 99}, {Text: string(make([]byte, 1025))}, {Prefix: "file:///tmp"}} {
		_, err = s.Records(ctx, q)
		require.Error(t, err)
	}
	retry := savedFixture("retry", "a.test", 200, 503)
	require.NoError(t, s.ImportRecords(ctx, []SavedRecord{RecordFromAnalysis("retry", retry)}))
	retry.Attempt = 2
	require.NoError(t, s.ImportRecords(ctx, []SavedRecord{RecordFromAnalysis("retry", retry)}))
	retried, err := s.Records(ctx, RecordQuery{Host: "a.test", From: 200})
	require.NoError(t, err)
	require.Len(t, retried, 2)
}
func TestSavedRecordPurgeRedirectAndWriteFence(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	a := savedFixture("a", "a.test", 1, 200)
	a.EffectiveURI = "http://blocked.test/"
	b := savedFixture("b", "good.test", 2, 200)
	require.NoError(t, s.ImportRecords(ctx, []SavedRecord{RecordFromAnalysis("a", a), RecordFromAnalysis("b", b)}))
	require.NoError(t, s.PurgeMatchingHosts(ctx, func(host string) bool { return host == "blocked.test" }))
	rows, err := s.Records(ctx, RecordQuery{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "good.test", rows[0].Host)
	policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	require.NoError(t, err)
	defer policy.Close()
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	s.SetProtection(policy)
	require.NoError(t, s.ImportRecords(ctx, []SavedRecord{RecordFromAnalysis("a", a)}))
	require.NoError(t, s.VerifyPurged(ctx, nil, []protection.Target{{Site: "blocked.test"}}))
	require.NoError(t, s.PurgeURL(ctx, b.URI))
	rows, err = s.Records(ctx, RecordQuery{Text: "Fixture"})
	require.NoError(t, err)
	require.Empty(t, rows)
	var count int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM records_text").Scan(&count))
	require.Zero(t, count)
}
func TestSavedRecordsMigrationAndFailedTransaction(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "report.sqlite")
	s, err := Open(path, false)
	require.NoError(t, err)
	require.NoError(t, s.Discover(ctx, []URL{{URI: "http://existing.test/"}}))
	require.NoError(t, s.Close())
	s, err = Open(path, false)
	require.NoError(t, err)
	defer s.Close()
	counts, err := s.Counts(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, counts.Known)
	_, err = s.db.Exec("CREATE TRIGGER injected_failure AFTER INSERT ON saved_records BEGIN SELECT RAISE(ABORT,'synthetic disk failure');END")
	require.NoError(t, err)
	c := savedFixture("fail", "a.test", 1, 200)
	require.Error(t, s.ImportRecords(ctx, []SavedRecord{RecordFromAnalysis("fail", c)}))
	var n int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM saved_records").Scan(&n))
	require.Zero(t, n)
	_, err = s.db.Exec("DROP TRIGGER injected_failure")
	require.NoError(t, err)
	require.NoError(t, s.ImportRecords(ctx, []SavedRecord{RecordFromAnalysis("fail", c)}))
}

func TestSavedRecordMetadataBounds(t *testing.T) {
	c := savedFixture("bounded", "a.test", 1, 200)
	c.Features["title"] = strings.Repeat("x", 2<<20)
	c.Error = strings.Repeat("y", 2<<20)
	r := RecordFromAnalysis("bounded", c)
	require.Len(t, r.Title, 500)
	require.Len(t, r.Error, 1000)
	payload, err := json.Marshal(r)
	require.NoError(t, err)
	require.Less(t, len(payload), 3000)
	c.EffectiveURI = "http://a.test/" + strings.Repeat("z", 9000)
	require.Empty(t, RecordFromAnalysis("bounded", c).Key)
}

func TestSavedRecordLegacySourceIdentity(t *testing.T) {
	c := savedFixture("", "old.test", 100, 200)
	first := RecordFromAnalysis("save:128", c)
	require.Equal(t, first.Key, RecordFromAnalysis("save:128", c).Key)
	c.URI = "http://replacement.test/page"
	require.NotEqual(t, first.Key, RecordFromAnalysis("save:128", c).Key)
	c.URI = "http://old.test/page"
	c.Attempt++
	require.NotEqual(t, first.Key, RecordFromAnalysis("save:128", c).Key)
}
