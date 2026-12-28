package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/spf13/cobra"
)

const clusterDeleted = "deleted"

func loadClusters(ctx context.Context) ([]client.Cluster, error) {
	var clusters []client.Cluster
	err := ui.WithSpinner("Loading clusters…", func() error {
		var err error
		clusters, err = coreClient.ListClusters(ctx, cfg.TeamID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return existingClusters(clusters), nil
}

func existingClusters(clusters []client.Cluster) []client.Cluster {
	return slices.DeleteFunc(clusters, func(c client.Cluster) bool { return c.Status == clusterDeleted })
}

// pickCluster returns the ID of the cluster a command acts on: an explicit name
// or ID, else an interactive picker. An ID is used as it is, so an API key that
// may not list clusters still works with one.
func pickCluster(ctx context.Context, arg string) (string, error) {
	if isObjectID(arg) {
		return arg, nil
	}
	clusters, err := loadClusters(ctx)
	if err != nil {
		return "", err
	}
	if arg != "" {
		clusters = clustersNamed(clusters, arg)
		if len(clusters) == 0 {
			return "", fmt.Errorf("cluster %q not found%s — see `brimble cluster list`", arg, teamSuffix())
		}
		if len(clusters) == 1 {
			return clusters[0].ID, nil
		}
		// Names aren't unique, so two clusters can share one.
		if !ui.IsInteractive() {
			return "", fmt.Errorf("%d clusters are called %q — pass the ID of the one you want: %s", len(clusters), arg, clusterIDs(clusters))
		}
		return selectCluster(fmt.Sprintf("Which %s?", arg), clusters)
	}
	if len(clusters) == 0 {
		return "", fmt.Errorf("no clusters yet%s", teamSuffix())
	}
	if !ui.IsInteractive() {
		return "", fmt.Errorf("a cluster is required — pass its name (see `brimble cluster list`)")
	}
	return selectCluster("Select a cluster", clusters)
}

func clustersNamed(clusters []client.Cluster, name string) []client.Cluster {
	var named []client.Cluster
	for _, c := range clusters {
		if strings.EqualFold(c.Name, name) {
			named = append(named, c)
		}
	}
	return named
}

func clusterIDs(clusters []client.Cluster) string {
	ids := make([]string, 0, len(clusters))
	for _, c := range clusters {
		ids = append(ids, c.ID)
	}
	return strings.Join(ids, ", ")
}

func selectCluster(title string, clusters []client.Cluster) (string, error) {
	opts := make([]ui.Option, 0, len(clusters))
	for _, c := range clusters {
		opts = append(opts, ui.Option{Label: clusterLabel(c, clusters), Value: c.ID})
	}
	return ui.Select(title, opts)
}

// clusterLabel adds the ID only where another cluster has the same name.
func clusterLabel(c client.Cluster, all []client.Cluster) string {
	label := c.Name + "  " + clusterStatus(c.Status)
	if len(clustersNamed(all, c.Name)) > 1 {
		label += "  " + ui.Dim(c.ID)
	}
	return label
}

func clusterStatus(status string) string {
	switch status {
	case "ready":
		return ui.Green("● Ready")
	case "creating":
		return ui.Yellow("● Creating")
	case "deleting":
		return ui.Yellow("● Deleting")
	case "failed":
		return ui.Red("● Failed")
	case "reconciliation_required":
		return ui.Yellow("● Needs attention")
	}
	return ui.Dim("● " + status)
}

func newClusterListCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List your clusters",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			clusters, err := loadClusters(cmd.Context())
			if err != nil {
				return err
			}
			if jsonOutput() {
				return printResult(clusters)
			}
			if len(clusters) == 0 {
				ui.Info("No clusters yet%s", teamSuffix())
				return nil
			}
			ui.Table([]string{"NAME", "STATUS", "KUBERNETES", "REGION", "CREATED", "ID"}, clusterRows(clusters))
			return nil
		},
	}
}

func clusterRows(clusters []client.Cluster) [][]string {
	rows := make([][]string, 0, len(clusters))
	for _, c := range clusters {
		rows = append(rows, []string{c.Name, clusterStatus(c.Status), c.KubernetesVersion, c.Region, formatAgo(c.CreatedAt), ui.Dim(c.ID)})
	}
	return rows
}
