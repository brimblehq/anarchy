package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/brimblehq/anarchy/internal/egressnet"
	"github.com/spf13/cobra"
)

func newNodeEgressCmd() *cobra.Command {
	parent := &cobra.Command{Use: "egress", Short: "Operate a dedicated Brimble outgoing gateway", Args: cobra.NoArgs}
	var profile string
	gateway := &cobra.Command{
		Use:   "gateway",
		Short: "Apply durable gateway policy without traffic-expiring leases",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS != "linux" || os.Geteuid() != 0 {
				return errors.New("run the outgoing gateway supervisor as root on Linux")
			}
			if profile == "" {
				return errors.New("--profile must name the root-private controller policy")
			}
			store := egressnet.FileStore{}
			unlock, err := store.Lock()
			if err != nil {
				return err
			}
			defer unlock()
			key, _, err := store.Key()
			if err != nil {
				manager := &egressnet.Manager{Commands: egressnet.LocalCommands{}}
				return errors.Join(err, manager.Close(cmd.Context()))
			}
			manager := &egressnet.Manager{Store: store, Commands: egressnet.LocalCommands{}, PrivateKey: key}
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return manager.RunDurable(ctx, profile, func(p egressnet.Profile) {
				_ = json.NewEncoder(cmd.OutOrStdout()).
					Encode(map[string]any{"status": "Applied", "gatewayId": p.GatewayID, "epoch": p.Epoch, "revision": p.Revision, "activeIntent": p.Active, "expiresAt": p.ExpiresAt})
			})
		},
	}
	gateway.Flags().StringVar(&profile, "profile", "", "Root-owned mode-0600 gateway profile; refreshed by the trusted controller")
	key := &cobra.Command{
		Use:   "gateway-key",
		Short: "Print this gateway's WireGuard public key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			store := egressnet.FileStore{}
			unlock, err := store.Lock()
			if err != nil {
				return err
			}
			defer unlock()
			_, public, err := store.Key()
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"publicKey": public})
		},
	}
	parent.AddCommand(gateway, key)
	addEgressControlCommands(parent)
	addAppEgressCommands(parent)
	return parent
}
