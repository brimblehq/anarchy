//go:build linux

package noderecovery

import (
	"os"
	"syscall"
)

func secureOwner(info os.FileInfo) bool {
	s, ok := info.Sys().(*syscall.Stat_t)
	return ok && s.Uid == 0 && info.Mode().Perm()&0022 == 0
}
