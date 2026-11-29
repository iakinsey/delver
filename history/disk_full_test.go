package history

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestHistoryRealDiskFullConversionPreservesSource(t *testing.T) {
	parent := os.Getenv("DELVER_STORAGE_FAULT_ROOT")
	if parent == "" {
		t.Skip("set DELVER_STORAGE_FAULT_ROOT to a private <=32 MiB tmpfs")
	}
	var fs syscall.Statfs_t
	require.NoError(t, syscall.Statfs(parent, &fs))
	require.LessOrEqual(t, fs.Blocks*uint64(fs.Bsize), uint64(32<<20))
	root, e := os.MkdirTemp(parent, "history-fault-")
	require.NoError(t, e)
	defer os.RemoveAll(root)
	path := filepath.Join(root, "results.jsonl")
	raw := []byte(strings.Repeat("{\"synthetic\":true}\n", 100000))
	require.NoError(t, os.WriteFile(path, raw, 0600))
	f, e := os.Create(filepath.Join(root, "filler"))
	require.NoError(t, e)
	for {
		_, e = f.Write(make([]byte, 32<<10))
		if e != nil {
			break
		}
	}
	require.NoError(t, f.Close())
	require.ErrorIs(t, e, syscall.ENOSPC)
	require.Error(t, Convert(context.Background(), path, Options{SegmentBytes: 1 << 20}, nil))
	require.NoError(t, os.Remove(filepath.Join(root, "filler")))
	require.Equal(t, raw, readAll(t, path))
	require.NoError(t, Convert(context.Background(), path, Options{SegmentBytes: 1 << 20}, nil))
	require.Equal(t, raw, readAll(t, path))
}

func TestHistoryRealDiskFullRewritePreservesSource(t *testing.T) {
	parent := os.Getenv("DELVER_STORAGE_FAULT_ROOT")
	if parent == "" {
		t.Skip("set DELVER_STORAGE_FAULT_ROOT to a private <=32 MiB tmpfs")
	}
	var fs syscall.Statfs_t
	require.NoError(t, syscall.Statfs(parent, &fs))
	require.LessOrEqual(t, fs.Blocks*uint64(fs.Bsize), uint64(32<<20))
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "compressed"}[compressed], func(t *testing.T) {
			root, e := os.MkdirTemp(parent, "rewrite-fault-")
			require.NoError(t, e)
			defer os.RemoveAll(root)
			path := filepath.Join(root, "results.jsonl")
			original := []byte(strings.Repeat("{\"synthetic\":true}\n", 100000))
			require.NoError(t, os.WriteFile(path, original, 0600))
			if compressed {
				require.NoError(t, Convert(context.Background(), path, Options{SegmentBytes: 1 << 20}, nil))
			}
			filler, e := os.Create(filepath.Join(root, "filler"))
			require.NoError(t, e)
			for {
				if _, e = filler.Write(make([]byte, 32<<10)); e != nil {
					break
				}
			}
			require.NoError(t, filler.Close())
			require.ErrorIs(t, e, syscall.ENOSPC)
			rewrite := func() error {
				return Rewrite(context.Background(), path, func(raw []byte) ([]byte, bool, error) { return raw, true, nil })
			}
			require.Error(t, rewrite())
			require.NoError(t, os.Remove(filepath.Join(root, "filler")))
			require.Equal(t, original, readAll(t, path))
			require.Equal(t, compressed, Segmented(path))
			require.NoError(t, rewrite())
			require.Equal(t, original, readAll(t, path))
		})
	}
}

func TestHistoryRealDiskFullLiveRewritePreservesSource(t *testing.T) {
	parent := os.Getenv("DELVER_STORAGE_FAULT_ROOT")
	if parent == "" {
		t.Skip("set DELVER_STORAGE_FAULT_ROOT to a private <=32 MiB tmpfs")
	}
	var fs syscall.Statfs_t
	require.NoError(t, syscall.Statfs(parent, &fs))
	require.LessOrEqual(t, fs.Blocks*uint64(fs.Bsize), uint64(32<<20))
	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprint(compressed), func(t *testing.T) {
			root, e := os.MkdirTemp(parent, "live-rewrite-fault-")
			require.NoError(t, e)
			defer os.RemoveAll(root)
			path := filepath.Join(root, "results.jsonl")
			original := []byte(strings.Repeat("{\"fixture\":true}\n", 100000))
			require.NoError(t, os.WriteFile(path, original, 0600))
			if compressed {
				require.NoError(t, Convert(context.Background(), path, Options{SegmentBytes: 1 << 20}, nil))
			}
			filler, e := os.Create(filepath.Join(root, "filler"))
			require.NoError(t, e)
			for {
				if _, e = filler.Write(make([]byte, 32<<10)); e != nil {
					break
				}
			}
			require.NoError(t, filler.Close())
			require.ErrorIs(t, e, syscall.ENOSPC)
			rewrite := func() error {
				return RewriteLive(context.Background(), path, func(line []byte) ([]byte, bool, error) { return line, true, nil }, nil)
			}
			require.Error(t, rewrite())
			require.NoError(t, os.Remove(filepath.Join(root, "filler")))
			require.Equal(t, original, readAll(t, path))
			require.NoError(t, rewrite())
			require.Equal(t, original, readAll(t, path))
			require.Equal(t, compressed, Segmented(path))
		})
	}
}
