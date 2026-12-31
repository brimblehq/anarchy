package cmd

import (
	"fmt"
	"github.com/brimblehq/anarchy/internal/nodeagent"
	"github.com/spf13/cobra"
	"os"
	"runtime"
)

func newNodeUpdateCmd() *cobra.Command {
	var archive, sum, want string
	var rollback bool
	c := &cobra.Command{
		Use:   "update",
		Short: "Stage a pinned node-agent update or restore its previous version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtime.GOOS != "linux" || os.Geteuid() != 0 {
				return fmt.Errorf("node updates require root on Linux")
			}
			if rollback && (archive != "" || sum != "" || want != "") {
				return fmt.Errorf("rollback uses the retained binary, not new archive flags")
			}
			if err := nodeagent.Stage(cmd.Context(), archive, sum, want, rollback); err != nil {
				return err
			}
			fmt.Fprintln(
				cmd.OutOrStdout(),
				"Verified update staged; the running supervisor applies it at the next idle cycle. Inspect /var/lib/brimble/agent for status.",
			)
			return nil
		},
	}
	c.Flags().StringVar(&archive, "archive-url", "", "Pinned HTTPS release archive")
	c.Flags().StringVar(&sum, "sha256", "", "Trusted archive SHA-256")
	c.Flags().StringVar(&want, "version", "", "Exact expected release version")
	c.Flags().BoolVar(&rollback, "rollback", false, "Stage the retained previous executable")
	return c
}
