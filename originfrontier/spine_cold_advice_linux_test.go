//go:build linux

package originfrontier

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Only this closed experiment's immutable SST files and generated cold files
// are advised away. Never use the machine-wide drop_caches interface.
func coldDirectoryEvictProjectPages(source string, files []*os.File) error {
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sst" {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return os.ErrPermission
		}
		f, err := os.Open(filepath.Join(source, entry.Name()))
		if err != nil {
			return err
		}
		err = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	for _, f := range files {
		if err := unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
			return err
		}
	}
	return nil
}
