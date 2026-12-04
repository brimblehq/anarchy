//go:build linux

package nodecomponents

import (
	"os"
	"syscall"
)

func tokenOwner(s os.FileInfo) bool {
	v, ok := s.Sys().(*syscall.Stat_t)
	return ok && v.Uid == uint32(os.Geteuid()) && v.Nlink == 1
}
