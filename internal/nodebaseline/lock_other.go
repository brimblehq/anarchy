//go:build !linux

package nodebaseline

import "os"

func claim(string) (func(), error) { return nil, os.ErrInvalid }

func fileOwner(os.FileInfo) bool { return true }
