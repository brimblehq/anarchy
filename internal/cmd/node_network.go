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
	var requireCrossNode, guardrails bool
	cmd := &cobra.Command{
		Use:   "verify-network",
		Short: "Check pod connectivity and network policy with disposable test pods",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if timeout <= 0 {
				return fmt.Errorf("--timeout must be positive")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			verify := nodeinstall.VerifyNetwork
			if requireCrossNode {
				verify = nodeinstall.VerifyCrossNodeNetwork
			}
			kubectl := nodecomponents.LocalKubectl{K3s: k3s, Kubeconfig: kubeconfig}
			if err := verify(ctx, kubectl, image, time.Second); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, "Pod connectivity and network policy passed: allow, deny, allow.")
			if !guardrails {
				return nil
			}
			result, err := nodeinstall.VerifyGuardrails(ctx, kubectl, image, time.Second)
			if err != nil {
				return fmt.Errorf("customer network rules: %w", err)
			}
			for _, line := range result.Proven {
				fmt.Fprintln(out, "Proven:", line)
			}
			for _, line := range result.Skipped {
				fmt.Fprintln(out, "Not proven:", line)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&image, "image", "", "Digest-pinned image providing BusyBox sh, wget, httpd, and for --guardrails nc (with -z) and nslookup")
	cmd.Flags().
		BoolVar(&guardrails, "guardrails", false, "Also prove Brimble's customer network rules (metadata, etcd and load-balancer ports blocked; DNS kept)")
	cmd.Flags().StringVar(&k3s, "k3s", nodeinstall.BinaryPath, "Installed k3s binary")
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "/etc/rancher/k3s/k3s.yaml", "Local admin kubeconfig")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "Maximum time for the complete network check")
	cmd.Flags().BoolVar(&requireCrossNode, "require-cross-node", false, "Require two Ready nodes; never accept a same-node fallback")
	return cmd
}
