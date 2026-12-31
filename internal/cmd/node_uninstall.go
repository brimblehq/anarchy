package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/brimblehq/anarchy/internal/nodeinstall"
	"github.com/brimblehq/anarchy/internal/nodeuninstall"
	"github.com/spf13/cobra"
)

type localFiles struct{}

func (localFiles) ReadFile(path string) ([]byte, error)     { return os.ReadFile(path) }
func (localFiles) RemoveAll(path string) error              { return os.RemoveAll(path) }
func (localFiles) EvalSymlinks(path string) (string, error) { return filepath.EvalSymlinks(path) }

func newNodeUninstallCmd() *cobra.Command {
	var yes, dryRun, keepCLI bool
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove Kubernetes and everything Brimble installed from this machine",
		Long: "Stops the Brimble node agent, k3s and WireGuard, ends the cluster's containers, and deletes k3s, " +
			"Brimble's tokens and keys, and all cluster data on this machine, including local volumes. Remove the " +
			"machine from its cluster first if the cluster is still running. Use --dry-run to see every step first.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS != "linux" || (!dryRun && os.Geteuid() != 0) {
				return fmt.Errorf("node uninstall must run as root on Linux")
			}
			if !yes && !dryRun {
				return fmt.Errorf(
					"this deletes all cluster data on this machine, including local volumes: run again with --yes, or --dry-run to see what it does",
				)
			}
			remover := nodeuninstall.Remover{
				Commands: nodeinstall.LocalRunner{},
				Files:    localFiles{},
				DryRun:   dryRun,
				KeepCLI:  keepCLI,
				Logf:     func(format string, args ...any) { fmt.Fprintf(cmd.OutOrStdout(), format+"\n", args...) },
			}
			if err := remover.Uninstall(cmd.Context()); err != nil {
				return fmt.Errorf("uninstall did not finish cleanly:\n%w", err)
			}
			if !dryRun {
				fmt.Fprintln(cmd.OutOrStdout(), "Brimble and Kubernetes were removed from this machine.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm deleting all cluster data on this machine")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print every step without changing anything")
	cmd.Flags().BoolVar(&keepCLI, "keep-cli", false, "Leave the brimble CLI installed")
	return cmd
}
