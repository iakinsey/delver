package report

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"path/filepath"
	"testing"
)

// This fixture compiles on the pre-change revision as well. The candidate
// records searchable metadata in the existing discovery transaction.
func BenchmarkReportSavedRecordWrite(b *testing.B) {
	for _, links := range []int{0, 12} {
		b.Run(fmt.Sprintf("links-%d", links), func(b *testing.B) { benchmarkSavedRecordWrite(b, links) })
	}
}
func benchmarkSavedRecordWrite(b *testing.B, linkCount int) {
	ctx := context.Background()
	s, err := Open(filepath.Join(b.TempDir(), "report.sqlite"), false)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	writer, extended := interface{}(s).(interface {
		RecordDiscovery(context.Context, string, message.CompositeAnalysis, []URL) error
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		uri := fmt.Sprintf("http://host-%d.test/page/%d", i%100, i)
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(fmt.Sprint(i))}, Timestamp: int64(i + 1), HTTPCode: 200, Success: true, ElapsedTimeMs: 20, BytesReceived: 8192, BytesStored: 8192, Header: map[string][]string{"Content-Type": {"text/html"}}}, Features: map[string]interface{}{"title": "Synthetic record title", "language": map[string]interface{}{"name": "English"}}}
		links := []URL{}
		for j := 0; j < linkCount; j++ {
			links = append(links, URL{URI: fmt.Sprintf("http://target-%d.test/page/%d", j, i), Origin: uri})
		}
		if err = s.Response(ctx, uri, 200); err != nil {
			b.Fatal(err)
		}
		if extended {
			err = writer.RecordDiscovery(ctx, fmt.Sprint(i), c, links)
		} else {
			err = s.Discover(ctx, links)
		}
		if err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "pages/s")
}
