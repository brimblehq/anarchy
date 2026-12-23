package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/spf13/cobra"
)

func newNodeCheckCmd() *cobra.Command {
	var options nodeinstall.Options
	var role string
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Check a Kubernetes node without changing it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			options.Role = nodeinstall.Role(role)
			result, err := nodeinstall.Preflight(cmd.Context(), nodeinstall.LocalProbe{}, options)
			if err != nil {
				return err
			}
			if flagOutput == "json" {
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
					return err
				}
			} else {
				for _, check := range result.Checks {
					state := "PASS"
					if !check.Passed {
						state = "FAIL"
						if check.Warning {
							state = "WARN"
						}
					}
					fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %s\n", state, check.Name, check.Detail)
				}
			}
			if !result.Passed() {
				return fmt.Errorf("preflight failed; nothing on this machine was changed")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&role, "role", "", "Assigned node role: server or worker")
	cmd.Flags().StringVar(&options.ServiceAddress, "service-address", "", "Node API address (host:port) to check")
	cmd.Flags().StringVar(&options.JoinURL, "join-url", "", "Cluster API URL for joining nodes; omit for the first server")
	cmd.Flags().BoolVar(&options.RequireInstanceData, "require-instance-data", false, "Require a cloud-init instance id on provisioned nodes")
	cmd.Flags().BoolVar(&options.RequireVirtualization, "require-virtualization", false, "Check hardware virtualization on dedicated servers")
	return cmd
}
