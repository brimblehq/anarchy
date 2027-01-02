package filelock

import (
	"path/filepath"
	"testing"
)

func TestLockAllowsOneHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "execution.lock")
	unlock, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := Lock(path); err == nil {
		second()
		t.Fatal("a held lock was given out again")
	}
	unlock()
	unlock, err = Lock(path)
	if err != nil {
		t.Fatal("a released lock stayed held", err)
	}
	unlock()
}
