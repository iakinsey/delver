//go:build windows || plan9

package recovery

import (
	"fmt"
	"os"
)

func lockReplayDirectory(string) (*os.File, error) {
	return nil, fmt.Errorf("offline replay snapshots require the supported Unix directory-lock protocol")
}
