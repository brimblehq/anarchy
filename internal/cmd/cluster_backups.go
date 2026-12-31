package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/spf13/cobra"
)

const (
	platformBackups = "platform"
	externalBackups = "external"
)

type clusterBackupFlags struct {
	endpoint      string
	bucketName    string
	region        string
	accessKeyID   string
	brimble       bool
	retentionDays int
	yes           bool
}

func newClusterBackupsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "backups",
		Aliases: []string{"backup"},
		Short:   "See and change where a cluster's backups are stored",
		Long: `See and change where a cluster's backups are stored.

Brimble backs up every cluster's settings and secrets (not the data in its
volumes) and keeps the backups, unless you choose your own S3-compatible bucket.`,
	}
	cmd.AddCommand(newClusterBackupsStatusCmd(), newClusterBackupsSetCmd())
	return cmd
}

func newClusterBackupsStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status [cluster]",
		Short: "Show where backups are stored and whether they work",
		Example: `  brimble cluster backups status my-cluster
  brimble cluster backups status my-cluster -o json`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			clusterID, err := pickCluster(cmd.Context(), argOr(args, 0))
			if err != nil {
				return err
			}
			var settings client.ClusterBackupSettings
			err = ui.WithSpinner("Loading backup settings…", func() error {
				var err error
				settings, err = coreClient.ClusterBackupSettings(cmd.Context(), clusterID, cfg.TeamID)
				return err
			})
			if err != nil {
				return err
			}
			if jsonOutput() {
				return printResult(settings)
			}
			printClusterBackups(settings)
			return nil
		},
	}
}

func newClusterBackupsSetCmd() *cobra.Command {
	var flags clusterBackupFlags
	cmd := &cobra.Command{
		Use:   "set [cluster]",
		Short: "Store backups in your own bucket, or change how long Brimble keeps them",
		Long: `Store a cluster's backups in your own S3-compatible bucket, move them back to
Brimble, or change how long Brimble keeps them.

Before anything changes, Brimble writes, reads and deletes a small test file in
your bucket, so the access key must be allowed to do all three.

Only new backups go to the new place; older ones stay where they are. Brimble
never deletes finished backups from your bucket: set an expiry rule on it. If your bucket
stops working, backups fail until it is fixed, and Kubernetes upgrades wait.

The secret key is read from BRIMBLE_BUCKET_SECRET_ACCESS_KEY, or asked for in a
terminal. To replace the access keys, run the command again with the new ones.`,
		Example: `  brimble cluster backups set my-cluster --endpoint https://s3.eu-west-1.amazonaws.com \
    --bucket-name my-cluster-backups --region eu-west-1 --access-key-id AKIA…
  brimble cluster backups set my-cluster --brimble
  brimble cluster backups set my-cluster --retention-days 14`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("region") && flags.endpoint == "" {
				return errors.New("--region requires --endpoint")
			}
			request, err := flags.request(cmd.Flags().Changed("retention-days"))
			if err != nil {
				return err
			}
			clusterID, err := pickCluster(cmd.Context(), argOr(args, 0))
			if err != nil {
				return err
			}
			if request.Destination != nil {
				prompt := fmt.Sprintf("Store this cluster's new backups in %s? Older backups stay where they are.", describeDestination(request.Destination.Type, *request.Destination))
				ok, err := confirmOrAbort(flags.yes, prompt, false)
				if err != nil || !ok {
					return err
				}
			}
			if err := flags.addSecretKey(request.Destination); err != nil {
				return err
			}
			var settings client.ClusterBackupSettings
			err = ui.WithSpinner("Saving backup settings…", func() error {
				var err error
				settings, err = coreClient.UpdateClusterBackupSettings(cmd.Context(), clusterID, request, cfg.TeamID)
				return err
			})
			if err != nil {
				return err
			}
			if jsonOutput() {
				return printResult(settings)
			}
			ui.Success("New backups go to %s", describeDestination(settings.Destination.Type, settings.Destination))
			if request.RetentionDays != nil {
				printKV("Kept for", backupRetention(settings.EffectiveRetentionDays))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&flags.endpoint, "endpoint", "", "S3 endpoint URL of your bucket (https)")
	cmd.Flags().StringVar(&flags.bucketName, "bucket-name", "", "Your bucket's name")
	cmd.Flags().StringVar(&flags.region, "region", "", "Your bucket's region")
	cmd.Flags().StringVar(&flags.accessKeyID, "access-key-id", "", "Access key ID for your bucket")
	cmd.Flags().BoolVar(&flags.brimble, "brimble", false, "Store backups with Brimble")
	cmd.Flags().IntVar(&flags.retentionDays, "retention-days", 0, "Days Brimble keeps backups (0 for your plan's default)")
	cmd.Flags().BoolVarP(&flags.yes, "yes", "y", false, "Skip confirmation")
	cmd.MarkFlagsRequiredTogether("endpoint", "bucket-name", "access-key-id")
	cmd.MarkFlagsMutuallyExclusive("endpoint", "brimble")
	cmd.MarkFlagsMutuallyExclusive("endpoint", "retention-days")
	cmd.MarkFlagsMutuallyExclusive("region", "brimble")
	return cmd
}

func (f clusterBackupFlags) request(retentionChanged bool) (client.UpdateClusterBackupSettingsRequest, error) {
	var request client.UpdateClusterBackupSettingsRequest
	switch {
	case f.endpoint != "":
		request.Destination = &client.BackupDestination{
			Type: externalBackups, Endpoint: f.endpoint, BucketName: f.bucketName, Region: f.region, AccessKeyID: f.accessKeyID,
		}
	case f.brimble:
		request.Destination = &client.BackupDestination{Type: platformBackups}
	}
	if retentionChanged {
		if f.retentionDays < 0 {
			return request, errors.New("--retention-days can't be negative")
		}
		request.RetentionDays = json.RawMessage("null")
		if f.retentionDays > 0 {
			request.RetentionDays = json.RawMessage(strconv.Itoa(f.retentionDays))
		}
	}
	if request.Destination == nil && request.RetentionDays == nil {
		return request, errors.New("nothing to change — pass --endpoint with --bucket-name and --access-key-id, --brimble, or --retention-days")
	}
	return request, nil
}

func (f clusterBackupFlags) addSecretKey(destination *client.BackupDestination) error {
	if destination == nil || destination.Type != externalBackups {
		return nil
	}
	secret := os.Getenv("BRIMBLE_BUCKET_SECRET_ACCESS_KEY")
	if secret == "" {
		var err error
		if secret, err = ui.Password("Secret access key for "+f.bucketName, ""); err != nil {
			return errors.New("set BRIMBLE_BUCKET_SECRET_ACCESS_KEY to the bucket's secret key")
		}
	}
	destination.SecretAccessKey = secret
	return nil
}

func backupRetention(days *int) string {
	if days == nil {
		return "as long as your bucket keeps them"
	}
	return fmt.Sprintf("%d days", *days)
}

func printClusterBackups(settings client.ClusterBackupSettings) {
	ui.Title("Cluster backups")
	printKV("Stored in", describeDestination(settings.Destination.Type, settings.Destination))
	printKV("Kept for", backupRetention(settings.EffectiveRetentionDays))
	if settings.LastBackupAt != nil {
		printKV("Last backup", formatAgo(*settings.LastBackupAt))
	} else {
		printKV("Last backup", ui.Yellow("none yet"))
	}
	if settings.Availability != nil {
		printKV("Latest object", *settings.Availability)
		if settings.AvailabilityCheckedAt != nil {
			printKV("Checked", formatAgo(*settings.AvailabilityCheckedAt))
		}
		if settings.LastAvailableAt != nil {
			printKV("Last available", formatAgo(*settings.LastAvailableAt))
		} else {
			printKV("Last available", "none confirmed among recent backups")
		}
	}
	if settings.LastFailedAt != nil {
		printKV("Last failure", ui.Red(formatAgo(*settings.LastFailedAt)))
	}
	if settings.BackupProblem != nil {
		printKV("Problem", *settings.BackupProblem)
	}
	fmt.Println()
}
