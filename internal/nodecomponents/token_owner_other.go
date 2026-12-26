//go:build !linux

package nodecomponents

import "os"

func tokenOwner(os.FileInfo) bool { return true }
