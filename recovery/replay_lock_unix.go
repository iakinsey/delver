//go:build !windows && !plan9

package recovery

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Badger v3 locks the directory inode, not the advisory LOCK pid file. Use
// that same protocol exclusively without loading every SST merely to copy a
// cleanly closed database. A live Badger owner makes this operation fail.
func lockReplayDirectory(path string) (*os.File, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	if e = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); e != nil {
		f.Close()
		return nil, fmt.Errorf("database owner has not released its directory lock: %w", e)
	}
	return f, nil
}
