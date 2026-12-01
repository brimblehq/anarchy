package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/brimblehq/anarchy/internal/nodecomponents"
	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/spf13/cobra"
)

func newNodeNetworkCmd() *cobra.Command {
	var image, k3s, kubeconfig string
	var timeout time.Duration
	var requireCrossNode bool
	cmd := &cobra.Command{Use: "verify-network", Short: "Check pod connectivity and network policy with disposable test pods", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if timeout <= 0 {
			return fmt.Errorf("--timeout must be positive")
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
		defer cancel()
		verify := nodeinstall.VerifyNetwork
		if requireCrossNode {
			verify = nodeinstall.VerifyCrossNodeNetwork
		}
		if err := verify(ctx, nodecomponents.LocalKubectl{K3s: k3s, Kubeconfig: kubeconfig}, image, time.Second); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Pod connectivity and network policy passed: allow, deny, allow.")
		return nil
	}}
	cmd.Flags().StringVar(&image, "image", "", "Digest-pinned image providing BusyBox sh, wget and httpd")
	cmd.Flags().StringVar(&k3s, "k3s", nodeinstall.BinaryPath, "Installed k3s binary")
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "/etc/rancher/k3s/k3s.yaml", "Local admin kubeconfig")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "Maximum time for the complete network check")
	cmd.Flags().BoolVar(&requireCrossNode, "require-cross-node", false, "Require two Ready nodes; never accept a same-node fallback")
	return cmd
}
