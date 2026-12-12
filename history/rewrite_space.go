package history

import (
	"fmt"
	"path/filepath"
	"syscall"
)

// An atomic replacement needs room for its output as well as the source.
// Reserve is bounded by the existing maximum record size; small histories do
// not require a large filesystem merely to rewrite a small record.
func rewriteReserve(size int64) uint64 {
	return uint64(min(int64(MaxRecordBytes), max(int64(1<<20), size)))
}

func checkRewriteWorkspace(path string, needed uint64) error {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(filepath.Dir(path), &fs); err != nil {
		return err
	}
	var available uint64
	if fs.Bavail > 0 && fs.Bsize > 0 {
		available = uint64(fs.Bavail) * uint64(fs.Bsize)
	}
	if available < needed {
		return fmt.Errorf("%w: history rewrite requires %d bytes of free workspace; %d available", syscall.ENOSPC, needed, available)
	}
	return nil
}
