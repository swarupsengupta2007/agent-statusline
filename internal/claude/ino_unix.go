//go:build !windows

package claude

import (
	"os"
	"syscall"
)

// fileIno is fi's inode, used to notice a transcript replaced at the same path.
func fileIno(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}
