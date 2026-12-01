package cmd

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodenetwork"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"github.com/brimblehq/anarchy/internal/nodescaling"
	"github.com/brimblehq/anarchy/internal/nodesnapshot"
	"github.com/brimblehq/anarchy/internal/nodetelemetry"
	"github.com/spf13/cobra"
)

func newNodeInstallCmd() *cobra.Command {
	var role, address, tokenFile, caFile, observabilityFile, scalingFile, wireguardEndpoint string
	var byo, dedicated bool
	var timeout time.Duration
	cmd := &cobra.Command{Use: "install", Short: "Register and install an assigned k3s node", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return fmt.Errorf("node install must run as root on Linux")
		}
		if role != "server" && role != "worker" {
			return fmt.Errorf("--role must be server or worker, from this machine's role label")
		}
		if timeout <= 0 {
			return fmt.Errorf("--install-timeout must be positive")
		}
		var telemetry *nodetelemetry.Config
		if observabilityFile != "" {
			var err error
			telemetry, err = nodetelemetry.ReadConfig(observabilityFile)
			if err != nil {
				return err
			}
		}
		var scaling *nodescaling.Config
		if scalingFile != "" {
			var err error
			scaling, err = nodescaling.ReadConfig(scalingFile)
			if err != nil {
				return err
			}
		}
		token, err := nodecomponents.ReadToken(tokenFile)
		if err != nil {
			return err
		}
		conn, err := nodecomponents.Connect(address, token, caFile)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		options := nodeinstall.Options{Role: nodeinstall.Role(role), ServiceAddress: address, RequireInstanceData: !byo, RequireVirtualization: dedicated}
		client := nodepb.NewNodeAgentClient(conn)
		network := nodenetwork.Manager{Agent: client, Commands: nodenetwork.LocalCommands{}, Logf: func(format string, args ...any) {
			fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...)
		}}
		// Bring-your-own machines join the cluster's WireGuard network; only the public key leaves the machine.
		if byo {
			if options.WireGuardPublicKey, err = network.Key(); err != nil {
				return err
			}
			if options.WireGuardEndpoint = wireguardEndpoint; options.WireGuardEndpoint == "" {
				if options.WireGuardEndpoint, err = nodenetwork.DefaultEndpoint(); err != nil {
					return err
				}
			}
		}
		registrationCtx, cancel := context.WithTimeout(cmd.Context(), 15*time.Minute)
		err = nodeinstall.Register(registrationCtx, client, nodeinstall.LocalProbe{}, options, version)
		cancel()
		if err != nil {
			return err
		}
		if byo {
			if err := joinNetwork(cmd.Context(), network); err != nil {
				return err
			}
		}
		installer := nodeinstall.Installer{Probe: nodeinstall.LocalProbe{}, Commands: nodeinstall.LocalRunner{}, Options: options}
		kubectl := nodecomponents.LocalKubectl{K3s: nodeinstall.BinaryPath, Kubeconfig: "/etc/rancher/k3s/k3s.yaml"}
		manager := nodecomponents.RuntimeComponents{DNS: nodecomponents.Manager{Kubectl: kubectl}, Telemetry: nodetelemetry.Manager{Kubectl: kubectl, Config: telemetry}, Scaling: nodescaling.Manager{Kubectl: kubectl, Config: scaling}}
		// Control planes also take the encrypted etcd snapshots the cluster service schedules (BRI-792).
		snapshots, stopSnapshots := context.WithCancel(cmd.Context())
		defer stopSnapshots()
		if role == "server" {
			taker := nodesnapshot.Taker{Agent: client, Commands: nodesnapshot.LocalCommands{}, K3s: nodeinstall.BinaryPath, Logf: func(format string, args ...any) {
				fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...)
			}}
			go func() { _ = taker.Run(snapshots) }()
		}
		worker := nodecomponents.Worker{Agent: client, Components: manager, NodeInstaller: installer, InstallTimeout: timeout, OnStatus: func(results []*nodepb.ComponentStatus) {
			for _, result := range results {
				fmt.Fprintf(cmd.OutOrStdout(), "%s version=%s ready=%t: %s\n", result.GetName(), result.GetVersion(), result.GetReady(), result.GetDetail())
			}
		}}
		return worker.Run(cmd.Context())
	}}
	cmd.Flags().StringVar(&role, "role", "", "Machine role label: server or worker")
	cmd.Flags().StringVar(&address, "service-address", "", "TLS NodeAgent API address (host:port)")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Private file containing the one-time machine token")
	cmd.Flags().StringVar(&caFile, "ca-file", "", "Optional PEM CA for the node API")
	cmd.Flags().BoolVar(&byo, "bring-your-own", false, "Own machine: do not require cloud-init/provider identity (node token still required)")
	cmd.Flags().BoolVar(&dedicated, "require-virtualization", false, "Check virtualization support on dedicated hosts")
	cmd.Flags().StringVar(&wireguardEndpoint, "wireguard-endpoint", "", "Bring-your-own: host:port other nodes reach this machine's WireGuard on (UDP); default this machine's primary address and port 51820")
	cmd.Flags().DurationVar(&timeout, "install-timeout", 15*time.Minute, "Time limit for an assigned installation")
	cmd.Flags().StringVar(&observabilityFile, "observability-config", "", "Private file with external telemetry endpoints and credential file paths")
	cmd.Flags().StringVar(&scalingFile, "autoscaler-config", "", "Private per-cluster externalgrpc address and mTLS credential-file paths")
	return cmd
}
