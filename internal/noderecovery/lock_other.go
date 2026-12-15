//go:build !linux && !windows

package noderecovery

import "errors"

func lockFile(string) (func(), error) {
	return nil, errors.New("recovery file locking is unsupported on this platform")
}
