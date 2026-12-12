//go:build !linux

package originfrontier

import (
	"errors"
	"os"
)

func coldDirectoryEvictProjectPages(_ string, _ []*os.File) error {
	return errors.New("the controlled cold-cache screen requires Linux file advice")
}
