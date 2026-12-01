package cmd

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/brimblehq/anarchy/internal/nodenetwork"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// joinNetwork waits for the cluster service to hand out this machine's WireGuard network, applies it before k3s
// installs (k3s's node IP lives on it), keeps it in step as nodes join and leave, and restores it at every boot.
// Clusters on a provider network return at once.
func joinNetwork(ctx context.Context, network nodenetwork.Manager) error {
	var applied string
	delay := 2 * time.Second
	for {
		enabled, err := network.Sync(ctx, &applied)
		if err == nil {
			if !enabled {
				return nil
			}
			break
		}
		if grpcStatus, ok := status.FromError(err); !ok || !retryable(grpcStatus.Code()) {
			return fmt.Errorf("join the cluster's WireGuard network: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, 30*time.Second)
	}
	binary, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find this program for the boot unit: %w", err)
	}
	if err := network.InstallUnit(ctx, nodenetwork.UnitPath, binary); err != nil {
		return err
	}
	go func() { _ = network.Run(ctx) }()
	return nil
}

func retryable(code codes.Code) bool {
	return code == codes.Unavailable || code == codes.DeadlineExceeded || code == codes.Unauthenticated
}

// newNodeWireGuardUpCmd restores the saved WireGuard network at boot (run by brimble-wireguard.service).
func newNodeWireGuardUpCmd() *cobra.Command {
	return &cobra.Command{Use: "wireguard-up", Short: "Restore this machine's saved WireGuard network", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return fmt.Errorf("wireguard-up must run as root on Linux")
		}
		return nodenetwork.Manager{Commands: nodenetwork.LocalCommands{}}.Up(cmd.Context())
	}}
}
