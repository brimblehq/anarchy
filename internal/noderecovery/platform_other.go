//go:build !linux

package noderecovery

import (
	"errors"
	"os/exec"
)

func freeBytes(string) (uint64, error) { return 0, errors.New("host recovery requires Linux") }
func groupProcess(*exec.Cmd)           {}
