//go:build !linux

package nodeagent

import "os"

func owned(s os.FileInfo) bool    { return true }
func lock(string) (func(), error) { return nil, os.ErrInvalid }
