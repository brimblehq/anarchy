package cmd

import (
	"errors"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/brimblehq/anarchy/internal/egressnet"
	"github.com/brimblehq/anarchy/internal/egresspb"
	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/spf13/cobra"
)

func requireEgressRoot() error {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return errors.New("outgoing networking requires root on Linux")
	}
	return nil
}

func addEgressControlCommands(parent *cobra.Command) {
	var gatewayID, address, tokenFile, caFile string
	gateway := &cobra.Command{
		Use:   "gateway-agent",
		Short: "Reconcile gateway policy from the authenticated control service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireEgressRoot(); err != nil {
				return err
			}
			token, err := nodecomponents.ReadToken(tokenFile)
			if err != nil {
				return err
			}
			connection, err := nodecomponents.Connect(address, token, caFile)
			if err != nil {
				return err
			}
			defer func() { _ = connection.Close() }()
			store := egressnet.FileStore{}
			unlock, err := store.Lock()
			if err != nil {
				return err
			}
			defer unlock()
			private, _, err := store.Key()
			if err != nil {
				return errors.Join(err, (&egressnet.Manager{Commands: egressnet.LocalCommands{}}).Close(cmd.Context()))
			}
			manager := &egressnet.Manager{Commands: egressnet.LocalCommands{}, Store: store, PrivateKey: private}
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return manager.RunDurableControl(
				ctx,
				egresspb.NewEgressGatewayClient(connection),
				gatewayID,
				func(format string, args ...any) { cmd.PrintErrf(format+"\n", args...) },
			)
		},
	}
	gateway.Flags().StringVar(&gatewayID, "gateway-id", "", "Configured gateway identity")
	gateway.Flags().StringVar(&address, "service-address", "", "TLS node control API address")
	gateway.Flags().StringVar(&tokenFile, "token-file", "", "Root-private gateway credential file")
	gateway.Flags().StringVar(&caFile, "ca-file", "", "Optional PEM control API CA")
	parent.AddCommand(gateway)
}
