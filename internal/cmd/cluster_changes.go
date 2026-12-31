package cmd

import (
	"time"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/spf13/cobra"
)

const (
	changePending  = "pending"
	changeDone     = "done"
	changeFailed   = "failed"
	changeReplaced = "replaced"
)

func newClusterChangesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "changes [cluster]",
		Short: "Show the latest changes to a cluster and how each one ended",
		Long: `Show the 50 latest changes to a cluster, newest first: upgrades, worker pools,
add-ons, API settings, load balancers, outgoing IPs and more. Each one is pending,
done, failed or replaced by a newer change. A change that waits or failed also
shows the reason.`,
		Example: `  brimble cluster changes my-cluster
  brimble cluster changes my-cluster -o json`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			clusterID, err := pickCluster(cmd.Context(), argOr(args, 0))
			if err != nil {
				return err
			}
			var changes []client.ClusterChange
			err = ui.WithSpinner("Loading changes…", func() error {
				var err error
				changes, err = coreClient.ClusterChanges(cmd.Context(), clusterID, cfg.TeamID)
				return err
			})
			if err != nil {
				return err
			}
			if jsonOutput() {
				return printResult(changes)
			}
			if len(changes) == 0 {
				ui.Info("No changes to this cluster yet")
				return nil
			}
			ui.Table([]string{"STATE", "CHANGE", "ABOUT", "STARTED", "DETAILS"}, changeRows(changes))
			return nil
		},
	}
}

func changeRows(changes []client.ClusterChange) [][]string {
	rows := make([][]string, 0, len(changes))
	for _, change := range changes {
		details := change.Detail
		if details == "" && change.State != changeDone {
			details = change.Message
		}
		rows = append(rows, []string{changeState(change), change.Kind, change.Subject, formatAgo(change.StartedAt.Format(time.RFC3339)), details})
	}
	return rows
}

func changeState(change client.ClusterChange) string {
	switch change.State {
	case changePending:
		if change.Reason == "late" {
			return ui.Yellow("pending (slow)")
		}
		return ui.Yellow(changePending)
	case changeDone:
		return ui.Green(changeDone)
	case changeFailed:
		return ui.Red(changeFailed)
	case changeReplaced:
		return ui.Dim(changeReplaced)
	}
	return change.State
}
