package history

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The two cases exercise both the ordinary replacement stream and a lazy
// copy of a large unchanged prefix. Use fixed iterations on persistent disk;
// setup, verification and the source's initial Sync are outside measurement.
func BenchmarkLiveChangedHistory(b *testing.B) {
	for _, late := range []bool{false, true} {
		b.Run(fmt.Sprintf("late-change=%t", late), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "results.jsonl")
			line := []byte(`{"url":"http://fixture.test/","cycle":0,"metadata":"` + strings.Repeat("x", 1950) + "\"}\n")
			count := (64 << 20) / len(line)
			raw := bytes.Repeat(line, count)
			selected := 0
			if late {
				selected = count - 1
			}
			at := bytes.Index(line, []byte(`"cycle":0`)) + len(`"cycle":`)
			if err := os.WriteFile(path, raw, 0600); err != nil {
				b.Fatal(err)
			}
			f, err := os.OpenFile(path, os.O_RDWR, 0600)
			if err != nil {
				b.Fatal(err)
			}
			if err := f.Sync(); err != nil {
				f.Close()
				b.Fatal(err)
			}
			f.Close()
			before, hasIO := benchmarkHistoryWriteBytes()
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				position := 0
				digit := byte('0' + (i+1)%2)
				err := RewriteLive(context.Background(), path, func(line []byte) ([]byte, bool, error) {
					change := position == selected
					position++
					if !change {
						return line, false, nil
					}
					copy := bytes.Clone(line)
					copy[at] = digit
					return copy, true, nil
				}, nil)
				if err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				raw[selected*len(line)+at] = digit
				actual, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(actual, raw) {
					b.Fatal("rewrite changed another record or lost output", err)
				}
				b.StartTimer()
			}
			b.StopTimer()
			if after, ok := benchmarkHistoryWriteBytes(); hasIO && ok && after >= before {
				b.ReportMetric(float64(after-before)/float64(b.N), "write-B/op")
			}
		})
	}
}

// Use -benchtime=1x -count=5 on persistent storage to include the old
// replacement-file synchronization cost, rather than measuring only parsing.
func BenchmarkLiveUnchangedHistory(b *testing.B) {
	path := filepath.Join(b.TempDir(), "results.jsonl")
	line := append([]byte(`{"url":"http://fixture.test/","metadata":"`), bytes.Repeat([]byte("x"), 1990)...)
	line = append(line, []byte("\"}\n")...)
	raw := bytes.Repeat(line, (64<<20)/len(line))
	if err := os.WriteFile(path, raw, 0600); err != nil {
		b.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		b.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		b.Fatal(err)
	}
	f.Close()
	beforeWrites, hasIO := benchmarkHistoryWriteBytes()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := RewriteLive(context.Background(), path, func(raw []byte) ([]byte, bool, error) {
			return raw, false, nil
		}, nil); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if after, ok := benchmarkHistoryWriteBytes(); hasIO && ok && after >= beforeWrites {
		b.ReportMetric(float64(after-beforeWrites)/float64(b.N), "write-B/op")
	}
}

func benchmarkHistoryWriteBytes() (uint64, bool) {
	raw, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if value, ok := strings.CutPrefix(line, "write_bytes: "); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}
