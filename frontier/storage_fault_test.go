package frontier

import (
	"context"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Explicit fault gate: run in an otherwise empty private <=32 MiB tmpfs.
func TestStorageRealDiskFullReclamation(t *testing.T) {
	parent := os.Getenv("DELVER_STORAGE_FAULT_ROOT")
	if parent == "" {
		t.Skip("set DELVER_STORAGE_FAULT_ROOT to a private <=32 MiB tmpfs")
	}
	var fs syscall.Statfs_t
	require.NoError(t, syscall.Statfs(parent, &fs))
	require.LessOrEqual(t, fs.Blocks*uint64(fs.Bsize), uint64(32<<20))
	root, e := os.MkdirTemp(parent, "frontier-fault-")
	require.NoError(t, e)
	defer os.RemoveAll(root)
	p := StoreParams{Path: filepath.Join(root, "db"), CacheBudgetMB: 32, MinFreeBytes: 1}
	s, e := OpenStore(p)
	require.NoError(t, e)
	defer func() { s.Close() }()
	require.NoError(t, s.Admit(context.Background(), message.FetcherRequest{URI: "http://synthetic.test/preserved"}))
	before, e := s.Audit(context.Background(), io.Discard, nil)
	require.NoError(t, e)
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
	gcErr := s.Reclaim(context.Background())
	require.Error(t, gcErr)
	require.Contains(t, gcErr.Error(), "working headroom")
	require.Contains(t, s.ReclamationStats().LastError, "working headroom")
	require.NoError(t, os.Remove(filepath.Join(root, "filler")))
	after, e := s.Audit(context.Background(), io.Discard, nil)
	require.NoError(t, e)
	require.Equal(t, before.LogicalSHA256, after.LogicalSHA256)
	require.NoError(t, s.Close())
	s, e = OpenStore(p)
	require.NoError(t, e)
	restarted, e := s.Audit(context.Background(), io.Discard, nil)
	require.NoError(t, e)
	require.Equal(t, before.LogicalSHA256, restarted.LogicalSHA256)
}
