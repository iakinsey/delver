package history

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLiveCleanupLargeHistoryKeepsAppending(t *testing.T) {
	if os.Getenv("DELVER_CLEANUP_SCALE") != "1" {
		t.Skip("set DELVER_CLEANUP_SCALE=1 for the large-history cleanup workload")
	}
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprint(compressed), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.jsonl")
			f, err := os.Create(path)
			require.NoError(t, err)
			b := bufio.NewWriterSize(f, 1<<20)
			good := append([]byte("allowed "), bytes.Repeat([]byte("x"), 8192)...)
			good = append(good, '\n')
			bad := append([]byte("blocked "), good[8:]...)
			const records = 32768
			for n := 0; n < records; n++ {
				line := good
				if n%2 == 0 {
					line = bad
				}
				_, err = b.Write(line)
				require.NoError(t, err)
			}
			require.NoError(t, b.Flush())
			require.NoError(t, f.Sync())
			require.NoError(t, f.Close())
			writer, err := NewWriter(path, Options{Enabled: compressed, SegmentBytes: 8 << 20})
			require.NoError(t, err)
			defer writer.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var appends, maxWait atomic.Int64
			writeErr := make(chan error, 1)
			go func() {
				for {
					select {
					case <-ctx.Done():
						writeErr <- nil
						return
					case <-time.After(time.Millisecond):
					}
					start := time.Now()
					if e := writer.Append([]byte("tail\n")); e != nil {
						writeErr <- e
						return
					}
					wait := time.Since(start).Nanoseconds()
					if wait > maxWait.Load() {
						maxWait.Store(wait)
					}
					appends.Add(1)
				}
			}()
			start := time.Now()
			var n int64
			err = RewriteLive(ctx, path, func(line []byte) ([]byte, bool, error) {
				n++
				if bytes.HasPrefix(line, []byte("blocked ")) {
					return nil, true, nil
				}
				return line, false, nil
			}, nil)
			cancel()
			require.NoError(t, <-writeErr)
			require.NoError(t, err)
			require.Greater(t, appends.Load(), int64(5), "appends must progress while the large history is rewritten")
			r, err := Open(path)
			require.NoError(t, err)
			defer r.Close()
			reader := bufio.NewReader(r)
			var kept, tails int64
			for {
				line, e := ReadLine(reader)
				if len(line) > 0 {
					require.False(t, bytes.HasPrefix(line, []byte("blocked ")))
					if bytes.Equal(line, []byte("tail\n")) {
						tails++
					} else {
						require.Equal(t, good, line)
						kept++
					}
				}
				if e == io.EOF {
					break
				}
				require.NoError(t, e)
			}
			require.EqualValues(t, records/2, kept)
			require.Equal(t, appends.Load(), tails, "every committed concurrent append must survive exactly once")
			t.Logf("compressed=%t scanned=%d appends=%d max_append_wait=%s elapsed=%s", compressed, n, tails, time.Duration(maxWait.Load()), time.Since(start))
		})
	}
}
