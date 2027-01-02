//go:build linux || darwin

package runner

import (
	"os"
	"syscall"
)

func lockWorkspaceDir(dir *os.File) bool {
	info, err := dir.Stat()
	if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return false
	}
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}
