package nodeinstall

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type Files struct{ Root string }

func (f Files) Path(path string) string {
	root := f.Root
	if root == "" {
		root = string(filepath.Separator)
	}
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, "/")))
}
func (f Files) Write(path string, data []byte, mode os.FileMode) (bool, error) {
	target := f.Path(path)
	if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, data) {
		return false, os.Chmod(target, mode)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return false, err
	}
	file, err := os.CreateTemp(filepath.Dir(target), ".brimble-*")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return false, err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return false, err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(file.Name(), target); err != nil {
		return false, err
	}
	return true, nil
}

func fileHash(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("artifact is not a regular file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (f Files) Copy(source, path, expectedHash string, mode os.FileMode) (bool, error) {
	target := f.Path(path)
	if hash, err := fileHash(target); err == nil && hash == expectedHash {
		return false, os.Chmod(target, mode)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return false, err
	}
	in, err := os.Open(source)
	if err != nil {
		return false, err
	}
	defer func() { _ = in.Close() }()
	out, err := os.CreateTemp(filepath.Dir(target), ".brimble-*")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(out.Name()) }()
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, hash), in); err != nil {
		_ = out.Close()
		return false, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != expectedHash {
		_ = out.Close()
		return false, fmt.Errorf("cached artifact changed before installation")
	}
	if err := out.Chmod(mode); err != nil {
		_ = out.Close()
		return false, err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return false, err
	}
	if err := out.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(out.Name(), target); err != nil {
		return false, err
	}
	return true, nil
}
