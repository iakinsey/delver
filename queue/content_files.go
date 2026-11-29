package queue

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// WalkStoredFiles does not allocate a slice proportional to the backlog. Unknown
// directories and symlinks fail inventory rather than hiding recovery copies.
func WalkStoredFiles(ctx context.Context, path string, visit func(string, os.FileInfo) error) error {
	info, e := os.Lstat(path)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("queue directory ownership is ambiguous")
	}
	d, e := os.Open(path)
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	defer d.Close()
	for {
		entries, e := d.ReadDir(128)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("unsupported file type in queue inventory")
			}
			if entry.Name() == ".lock" {
				if info.Size() != 0 {
					return fmt.Errorf("unexpected queue lock contents")
				}
				continue
			}
			if err = visit(filepath.Join(path, entry.Name()), info); err != nil {
				return err
			}
		}
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
	}
}
