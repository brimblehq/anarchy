//go:build !linux

package clusteregress

import (
	"context"
	"errors"
	"github.com/brimblehq/anarchy/internal/egressnet"
)

func probePods(context.Context, egressnet.Commands, Config, func(string, ...any)) (map[string]bool, error) {
	consumed := map[string]bool{}

	return consumed, errors.New("pod source monitoring requires Linux network namespaces")
}
