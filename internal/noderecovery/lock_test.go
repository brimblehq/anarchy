//go:build linux || windows

package noderecovery

import (
	"path/filepath"
	"testing"
)

func TestLockFileAllowsOneHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "execution.lock")
	unlock, err := lockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := lockFile(path); err == nil {
		second()
		t.Fatal("a held lock was given out again")
	}
	unlock()
	unlock, err = lockFile(path)
	if err != nil {
		t.Fatal("a released lock stayed held", err)
	}
	unlock()
}
