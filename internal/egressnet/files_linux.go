//go:build linux

package egressnet

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const maxFile = 8 << 20

func CheckPrivatePath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || os.Geteuid() != 0 {
		return errors.New("gateway files require root and a clean absolute path")
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Uid != 0 || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o022 != 0 {
				return errors.New("gateway path has a symlink, non-root owner or writable ancestor")
			}
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func openPrivate(path string, flags int) (*os.File, error) {
	if err := CheckPrivatePath(path); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || stat.Uid != 0 || stat.Nlink != 1 || info.Mode().Perm() != 0o600 || info.Size() > maxFile {
		_ = file.Close()
		return nil, errors.New("gateway files must be root-owned regular files, mode 0600, no hardlinks, at most 8 MiB")
	}
	return file, nil
}

func ReadPrivateFile(path string) ([]byte, error) {
	file, err := openPrivate(path, syscall.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxFile+1))
	if len(data) > maxFile {
		return nil, errors.New("gateway file exceeds safety bound")
	}
	return data, err
}

func WritePrivateFile(path string, data []byte) error {
	if len(data) > maxFile {
		return errors.New("gateway state exceeds safety bound")
	}
	if err := CheckPrivatePath(path); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := CheckPrivatePath(path); err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		file, err := openPrivate(path, syscall.O_RDONLY)
		if err != nil {
			return err
		}
		_ = file.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".egress-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

// Lock serializes the daemon and key generation. Keep its descriptor for the
// entire process; removing a live lock file would create two independent locks.
func (s FileStore) Lock() (func(), error) {
	path := filepath.Join(s.dir(), "supervisor.lock")
	if err := CheckPrivatePath(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.dir(), 0o700); err != nil {
		return nil, err
	}
	file, err := openPrivate(path, syscall.O_CREAT|syscall.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, errors.New("another outgoing gateway supervisor holds the lock")
	}
	return func() { _ = file.Close() }, nil
}
