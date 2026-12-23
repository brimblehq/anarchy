package noderecovery

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
)

type LocalCommands struct{}
type bounded struct {
	bytes.Buffer
	exceeded bool
}

func (b *bounded) Write(data []byte) (int, error) {
	n := len(data)
	if b.Len()+n > 4<<20 {
		b.exceeded = true
		remaining := (4 << 20) - b.Len()
		if remaining > 0 {
			_, _ = b.Buffer.Write(data[:remaining])
		}
		return n, nil
	}
	return b.Buffer.Write(data)
}
func (LocalCommands) Run(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return nil, errors.New("host recovery commands require root on Linux")
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(input)
	var out bounded
	cmd.Stdout = &out
	var stderr bounded
	cmd.Stderr = &stderr
	groupProcess(cmd)
	runErr := cmd.Run()
	if out.exceeded || stderr.exceeded {
		return nil, errors.New("recovery command exceeded output limit")
	}
	if runErr != nil {
		return out.Bytes(), errors.New("recovery command failed")
	}
	return out.Bytes(), nil
}
