package queue

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func privateQueueFile(name string) bool {
	return strings.HasSuffix(name, writingSuffix) || strings.HasPrefix(name, ".outputs-")
}

// Called with exclusive preparation ownership before startup/recovery. These
// private files were never published; upstream deliveries still own replay.
func (s *fileQueue) removePrivateOrphansLocked() error {
	dir, err := os.Open(s.path)
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		entries, readErr := dir.ReadDir(128)
		for _, entry := range entries {
			if !privateQueueFile(entry.Name()) {
				continue
			}
			if entry.Type()&os.ModeType != 0 {
				return fmt.Errorf("unsupported private queue file")
			}
			if err := os.Remove(filepath.Join(s.path, entry.Name())); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
