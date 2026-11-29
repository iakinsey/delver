package history

import (
	"bytes"
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLiveRewritePreservesConcurrentAppends(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprint(compressed), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.jsonl")
			writer, e := NewWriter(path, Options{Enabled: compressed, SegmentBytes: 1 << 20})
			require.NoError(t, e)
			defer writer.Close()
			var expected bytes.Buffer
			for i := 0; i < 300; i++ {
				line := fmt.Sprintf("record-%d %s\n", i, strings.Repeat("x", 4000))
				require.NoError(t, writer.Append([]byte(line)))
				if i != 1 {
					expected.WriteString(line)
				}
			}
			before, e := Open(path)
			require.NoError(t, e)
			beforeInfo, e := before.Stat()
			require.NoError(t, e)
			before.Close()
			entered := make(chan struct{})
			release := make(chan struct{})
			done := make(chan error, 1)
			var once sync.Once
			go func() {
				done <- RewriteLive(context.Background(), path, func(line []byte) ([]byte, bool, error) {
					once.Do(func() { close(entered); <-release })
					if bytes.HasPrefix(line, []byte("record-1 ")) {
						return nil, true, nil
					}
					return line, false, nil
				}, nil)
			}()
			<-entered
			// More than the final tail bound: exercise unlocked catch-up as well.
			for i := 300; i < 400; i++ {
				line := fmt.Sprintf("record-%d %s\n", i, strings.Repeat("y", 4000))
				appended := make(chan error, 1)
				go func() { appended <- writer.Append([]byte(line)) }()
				select {
				case e := <-appended:
					require.NoError(t, e)
				case <-time.After(time.Second):
					t.Fatal("append blocked behind full rewrite")
				}
				expected.WriteString(line)
			}
			close(release)
			require.NoError(t, <-done)
			require.NoError(t, writer.Refresh())
			require.NoError(t, writer.Append([]byte("after commit\n")))
			expected.WriteString("after commit\n")
			require.Equal(t, expected.Bytes(), readAll(t, path))
			require.Equal(t, compressed, Segmented(path))
			after, e := Open(path)
			require.NoError(t, e)
			afterInfo, e := after.Stat()
			require.NoError(t, e)
			after.Close()
			require.NotEqual(t, beforeInfo.Sys(), afterInfo.Sys(), "replacement must invalidate byte-offset source checkpoints")
		})
	}
}
func TestLiveRewriteCancellationAndFenceLeaveOriginalIntact(t *testing.T) {
	for _, mode := range []string{"cancel", "fence", "partial"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.jsonl")
			original := []byte("old record\n")
			if mode == "partial" {
				original = []byte("unfinished")
			}
			require.NoError(t, os.WriteFile(path, original, 0600))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fence := func() error {
				if mode == "fence" {
					return fmt.Errorf("synthetic policy change")
				}
				return nil
			}
			e := RewriteLive(ctx, path, func(line []byte) ([]byte, bool, error) {
				if mode == "cancel" {
					cancel()
				}
				return []byte("replacement\n"), true, nil
			}, nil, fence)
			require.Error(t, e)
			actual, e := os.ReadFile(path)
			require.NoError(t, e)
			require.Equal(t, original, actual)
			require.False(t, rewriting(path))
		})
	}
}

func TestLiveRewriteCrashKeepsDurableConcurrentTail(t *testing.T) {
	if path := os.Getenv("DELVER_LIVE_REWRITE_CRASH_PATH"); path != "" {
		writer, e := NewWriter(path, Options{})
		if e != nil {
			panic(e)
		}
		_, e = writer.file.Stat()
		if e != nil {
			panic(e)
		}
		e = RewriteLive(context.Background(), path, func([]byte) ([]byte, bool, error) {
			if e := writer.Append([]byte("durable tail\n")); e != nil {
				panic(e)
			}
			if e := os.WriteFile(path+".entered", nil, 0600); e != nil {
				panic(e)
			}
			for {
				time.Sleep(time.Hour)
			}
		}, nil)
		panic(e)
	}
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprint(compressed), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.jsonl")
			original := []byte("original record\n")
			require.NoError(t, os.WriteFile(path, original, 0600))
			if compressed {
				require.NoError(t, Convert(context.Background(), path, Options{}, nil))
			}
			executable, e := os.Executable()
			require.NoError(t, e)
			child := exec.Command(executable, "-test.run=^TestLiveRewriteCrashKeepsDurableConcurrentTail$")
			child.Env = append(os.Environ(), "DELVER_LIVE_REWRITE_CRASH_PATH="+path)
			require.NoError(t, child.Start())
			defer func() {
				if child.Process != nil {
					child.Process.Kill()
				}
			}()
			require.Eventually(t, func() bool { _, e := os.Stat(path + ".entered"); return e == nil }, 5*time.Second, 10*time.Millisecond)
			require.NoError(t, child.Process.Kill())
			require.Error(t, child.Wait())
			recovered, e := NewWriter(path, Options{})
			require.NoError(t, e)
			defer recovered.Close()
			require.Equal(t, append(original, []byte("durable tail\n")...), readAll(t, path))
			require.NoError(t, recovered.Append([]byte("after recovery\n")))
			require.Equal(t, "original record\ndurable tail\nafter recovery\n", string(readAll(t, path)))
			orphans, e := filepath.Glob(path + ".history-rewrite-*")
			require.NoError(t, e)
			require.Empty(t, orphans)
		})
	}
}
