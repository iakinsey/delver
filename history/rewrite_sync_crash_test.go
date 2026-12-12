package history

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Kill before publication both before and after an intermediate temporary-file
// Sync. The acknowledged tail belongs to the original, not the partial copy.
func TestLivePlainRewriteCrashBeforePublishPreservesDurableTail(t *testing.T) {
	if path := os.Getenv("DELVER_PLAIN_REWRITE_CRASH_PATH"); path != "" {
		position, err := strconv.Atoi(os.Getenv("DELVER_PLAIN_REWRITE_CRASH_RECORD"))
		if err != nil {
			panic(err)
		}
		writer, err := NewWriter(path, Options{})
		if err != nil {
			panic(err)
		}
		count := 0
		err = RewriteLive(context.Background(), path, func(raw []byte) ([]byte, bool, error) {
			count++
			if count == position {
				if err := writer.Append([]byte("acknowledged tail\n")); err != nil {
					panic(err)
				}
				if err := os.WriteFile(path+".entered", nil, 0600); err != nil {
					panic(err)
				}
				for {
					time.Sleep(time.Hour)
				}
			}
			return append([]byte("changed "), raw...), true, nil
		}, nil)
		panic(err)
	}
	for _, position := range []int{64, 1024, 5000} {
		t.Run(fmt.Sprint(position), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.jsonl")
			line := append(bytes.Repeat([]byte("s"), 2047), '\n')
			original := bytes.Repeat(line, 6000)
			require.NoError(t, os.WriteFile(path, original, 0600))
			file, err := os.OpenFile(path, os.O_RDWR, 0600)
			require.NoError(t, err)
			require.NoError(t, file.Sync())
			require.NoError(t, file.Close())
			executable, err := os.Executable()
			require.NoError(t, err)
			child := exec.Command(executable, "-test.run=^TestLivePlainRewriteCrashBeforePublishPreservesDurableTail$")
			child.Env = append(os.Environ(), "DELVER_PLAIN_REWRITE_CRASH_PATH="+path, "DELVER_PLAIN_REWRITE_CRASH_RECORD="+strconv.Itoa(position))
			require.NoError(t, child.Start())
			defer func() { _ = child.Process.Kill() }()
			require.Eventually(t, func() bool { _, err := os.Stat(path + ".entered"); return err == nil }, 10*time.Second, 10*time.Millisecond)
			require.NoError(t, child.Process.Kill())
			require.Error(t, child.Wait())
			recovered, err := NewWriter(path, Options{})
			require.NoError(t, err)
			defer recovered.Close()
			require.Equal(t, append(original, []byte("acknowledged tail\n")...), readAll(t, path))
			require.NoError(t, recovered.Append([]byte("after restart\n")))
			require.Equal(t, append(append(original, []byte("acknowledged tail\n")...), []byte("after restart\n")...), readAll(t, path))
			orphans, err := filepath.Glob(path + ".history-rewrite-*")
			require.NoError(t, err)
			require.Empty(t, orphans)
		})
	}
}
