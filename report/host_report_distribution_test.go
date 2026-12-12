package report

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostReportDistributionCountsAndOrdering(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer s.Close()
	records := make([]SavedRecord, 0, 80)
	for i := 0; i < 80; i++ {
		status, outcome := 200, "success"
		if i%4 == 0 {
			status, outcome = 503, "failed"
		}
		title := fmt.Sprintf("Title %02d", i%25)
		if i < 30 {
			title = "Frequent title"
		}
		records = append(records, SavedRecord{Key: fmt.Sprint(i), URI: "http://distribution.test/page", Host: "distribution.test", Timestamp: int64(i + 1), Status: status, Outcome: outcome, Title: title, Duration: 12, Received: 400, Stored: 300, ContentType: "text/html", Language: "English", Redirect: "http://destination.test/"})
	}
	require.NoError(t, s.ImportRecords(context.Background(), records))
	got, err := s.HostReport(context.Background(), "distribution.test")
	require.NoError(t, err)
	require.EqualValues(t, 80, got.Attempts)
	require.EqualValues(t, 60, got.Successes)
	require.EqualValues(t, 20, got.Failures)
	require.EqualValues(t, 1, *got.First)
	require.EqualValues(t, 80, *got.Last)
	require.EqualValues(t, 12, *got.AverageDuration)
	require.EqualValues(t, 32000, got.Received)
	require.EqualValues(t, 24000, got.Stored)
	encoded, err := json.Marshal(got.Statuses)
	require.NoError(t, err)
	require.JSONEq(t, `[{"value":200,"count":60},{"value":503,"count":20}]`, string(encoded))
	require.Len(t, got.Titles, 20)
	require.Equal(t, "Frequent title", got.Titles[0]["value"])
	require.EqualValues(t, 30, got.Titles[0]["count"])
	require.Equal(t, "Title 00", got.Titles[1]["value"])
	require.Equal(t, "Title 18", got.Titles[19]["value"])
	for _, distribution := range [][]map[string]interface{}{got.ContentTypes, got.Languages, got.Redirects} {
		require.Len(t, distribution, 1)
		require.EqualValues(t, 80, distribution[0]["count"])
	}
	require.Len(t, got.Records, 10)
	require.EqualValues(t, 80, got.Records[0].Timestamp)
}
