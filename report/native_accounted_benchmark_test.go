package report

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
)

// Isolate the receiver's native-accounting path: the frontier owns exact URL
// receipts, while this transaction maintains host counts and graph edges.
// Every iteration contains new URLs; repeated known transitions are not used
// to manufacture a faster duplicate-only workload.
func BenchmarkNativeAccountedReport(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "report.sqlite"), false)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	base := make([]string, 128)
	for i := range base {
		base[i] = fmt.Sprintf("https://target%d.test/page/%d?observation=", i%8, i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		seq := int64(iteration + 1)
		u := SourceReport{Sequence: seq, AccountURLs: true, Edges: make([]URL, 128), URLChanges: make([]URLTransition, 129)}
		suffix := strconv.FormatInt(seq, 10)
		for i := range u.Edges {
			u.Edges[i] = URL{URI: base[i] + suffix, Origin: "https://source.test/"}
			u.URLChanges[i] = URLTransition{Index: uint16(i), Known: true}
		}
		u.Visited = []string{u.Edges[0].URI}
		u.URLChanges[128] = URLTransition{Index: 128, Visited: true}
		if _, err := s.ApplyReportSource(ctx, "benchmark/native", seq-1, seq, []SourceReport{u}); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	counts, err := s.Counts(ctx)
	if err != nil || counts.Known != int64(128*b.N) || counts.Visited != int64(b.N) || counts.Edges != 8 {
		b.Fatal("native report counts diverged", counts, err)
	}
}
