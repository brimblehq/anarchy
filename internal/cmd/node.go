package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodegate"
	"github.com/brimblehq/anarchy/internal/nodepb"
	"github.com/spf13/cobra"
)

func newNodeCmd() *cobra.Command {
	node := &cobra.Command{Use: "node", Short: "Manage Kubernetes components on an installed node",
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil }}
	var address, tokenFile, caFile, k3s, kubeconfig string
	var once bool
	var timeout time.Duration
	components := &cobra.Command{Use: "components", Short: "Install and observe assigned DNS components on a registered k3s server", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if address == "" || tokenFile == "" {
				return fmt.Errorf("--service-address and --token-file are required")
			}
			if runtime.GOOS != "linux" || os.Geteuid() != 0 {
				return fmt.Errorf("run node components as root on a Linux k3s server")
			}
			if timeout <= 0 {
				return fmt.Errorf("--install-timeout must be positive")
			}
			conn, err := nodecomponents.ConnectFile(
				address,
				tokenFile,
				caFile,
				func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) },
			)
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			worker := nodecomponents.Worker{
				Agent:          nodepb.NewNodeAgentClient(conn),
				Components:     nodecomponents.Manager{Kubectl: nodecomponents.LocalKubectl{K3s: k3s, Kubeconfig: kubeconfig}},
				Once:           once,
				InstallTimeout: timeout,
				OnStatus: func(results []*nodepb.ComponentStatus) {
					if flagOutput == "json" {
						_ = json.NewEncoder(cmd.OutOrStdout()).Encode(results)
						return
					}
					for _, result := range results {
						fmt.Fprintf(
							cmd.OutOrStdout(),
							"%s version=%s ready=%t: %s\n",
							result.GetName(),
							result.GetVersion(),
							result.GetReady(),
							result.GetDetail(),
						)
					}
				},
			}
			return worker.Run(cmd.Context())
		}}
	components.PersistentFlags().StringVar(&k3s, "k3s", "/usr/local/bin/k3s", "Installed k3s binary")
	components.PersistentFlags().StringVar(&kubeconfig, "kubeconfig", "/etc/rancher/k3s/k3s.yaml", "Local server kubeconfig")
	components.Flags().StringVar(&address, "service-address", "", "TLS NodeAgent API address (host:port)")
	components.Flags().StringVar(&tokenFile, "token-file", "", "Private file containing this machine's node token")
	components.Flags().StringVar(&caFile, "ca-file", "", "Optional PEM CA for the node API")
	components.Flags().BoolVar(&once, "once", false, "Report one result and exit instead of observing continuously")
	components.Flags().DurationVar(&timeout, "install-timeout", 5*time.Minute, "Maximum time for a component installation")
	var drainNode string
	drain := &cobra.Command{
		Use:   "check-drain",
		Short: "Refuse a drain without Ready DNS on another node",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return (nodecomponents.Manager{Kubectl: nodecomponents.LocalKubectl{K3s: k3s, Kubeconfig: kubeconfig}}).CheckDrain(cmd.Context(), drainNode)
		},
	}
	drain.Flags().StringVar(&drainNode, "node", "", "Node about to be drained")
	components.AddCommand(drain)
	node.AddCommand(components)
	node.AddCommand(newNodeBaselineCmd())
	node.AddCommand(newNodeUpdateCmd())
	node.AddCommand(newNodeEgressCmd())
	node.AddCommand(&cobra.Command{Use: "agent-version", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"Version": version, "OS": runtime.GOOS, "Arch": runtime.GOARCH})
	}})
	node.AddCommand(newNodeCheckCmd())
	node.AddCommand(newNodeInstallCmd())
	node.AddCommand(newNodeRecoveryCmd())
	node.AddCommand(newNodeRecoveryEdgeCmd())
	node.AddCommand(newNodeNetworkCmd())
	node.AddCommand(newNodeWireGuardUpCmd())
	node.AddCommand(newNodeUninstallCmd())
	node.AddCommand(&cobra.Command{Use: "gate", Hidden: true, Short: "Run the Kubernetes API deny gate (started by systemd)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return nodegate.Serve(cmd.Context()) }})
	return node
}
