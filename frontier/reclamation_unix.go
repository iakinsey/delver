package frontier

import (
	"fmt"
	"syscall"
)

func gcHeadroom(path string) error {
	var st syscall.Statfs_t
	if e := syscall.Statfs(path, &st); e != nil {
		return e
	}
	if st.Bavail*uint64(st.Bsize) < 64<<20 {
		return fmt.Errorf("reclamation requires 64 MiB working headroom")
	}
	return nil
}
