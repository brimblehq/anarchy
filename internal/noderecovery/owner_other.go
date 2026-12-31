//go:build !linux

package noderecovery

import "os"

// Host execution itself is Linux-only; alternate platforms support offline tests.
func secureOwner(os.FileInfo) bool { return false }
