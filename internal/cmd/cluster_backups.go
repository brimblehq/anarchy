package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/spf13/cobra"
)

const (
	platformBackups = "platform"
	externalBackups = "external"
)

type clusterBackupFlags struct {
	bucket        string
	selectBucket  bool
	schedule      string
	timezone      string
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
		Short:   "Manage a cluster's backup schedule, storage and retention",
		Long: `Manage a cluster's backup schedule, storage and retention.

Brimble backs up every cluster's settings and secrets (not the data in its
volumes) and keeps the backups, unless you select a workspace bucket or supply an external S3-compatible bucket.`,
	}
	cmd.AddCommand(newClusterBackupsStatusCmd(), newClusterBackupsSetCmd())
	return cmd
}

func newClusterBackupsStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status [cluster]",
		Short: "Show the backup schedule, destination and health",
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
		Short: "Change the backup schedule, storage or retention",
		Long: `Use a five-field cron or include a leading zero for seconds. Leave at least
five minutes between backups. The first schedule uses UTC unless you set
--timezone. Later changes keep your timezone.

Use --bucket with a bucket name or ID, or --select-bucket to choose from
your workspace. Brimble handles the credentials. Use --brimble to return
to platform-managed storage.

Before switching to your bucket, Brimble writes, reads and deletes a small test file in
your bucket, so the access key must be allowed to do all three.

Only new backups go to the new place; older ones stay where they are. Brimble
never deletes finished backups from your bucket: set an expiry rule on it. If your bucket
stops working, backups fail until it is fixed, and Kubernetes upgrades wait.

For external buckets, the secret key is read from BRIMBLE_BUCKET_SECRET_ACCESS_KEY or asked for in a
terminal. To replace the access keys, run the command again with the new ones.`,
		Example: `  brimble cluster backups set my-cluster --schedule "0 2 * * *" --timezone Africa/Lagos
  brimble cluster backups set my-cluster --schedule default
  brimble cluster backups set my-cluster --bucket production-backups
  brimble cluster backups set my-cluster --select-bucket
  brimble cluster backups set my-cluster --endpoint https://s3.eu-west-1.amazonaws.com \
    --bucket-name my-cluster-backups --region eu-west-1 --access-key-id AKIA…
  brimble cluster backups set my-cluster --brimble
  brimble cluster backups set my-cluster --retention-days 14`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeClusterArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("region") && flags.endpoint == "" {
				return errors.New("--region requires --endpoint")
			}
			if cmd.Flags().Changed("schedule") && strings.TrimSpace(flags.schedule) == "" {
				return errors.New("pass a cron expression or default to --schedule")
			}
			if cmd.Flags().Changed("timezone") && strings.TrimSpace(flags.timezone) == "" {
				return errors.New("pass a timezone such as Africa/Lagos to --timezone")
			}
			if cmd.Flags().Changed("bucket") && strings.TrimSpace(flags.bucket) == "" {
				return errors.New("pass a bucket name or ID to --bucket")
			}
			request, err := flags.request(cmd.Flags().Changed("retention-days"))
			if err != nil {
				return err
			}
			clusterID, err := pickCluster(cmd.Context(), argOr(args, 0))
			if err != nil {
				return err
			}
			if flags.bucket != "" || flags.selectBucket {
				request.Destination, err = pickBackupBucket(cmd.Context(), flags.bucket)
				if err != nil {
					return err
				}
			}
			if request.Destination != nil {
				prompt := fmt.Sprintf("Store this cluster's new backups in %s? Older backups stay where they are.", describeDestination(request.Destination.Type, *request.Destination))
				ok, err := confirmOrAbort(flags.yes, prompt, false)
				if err != nil || !ok {
					return err
				}
				request.Destination.Name = ""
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
			ui.Success("Backup settings updated")
			if request.Schedule != nil || request.Timezone != "" {
				printBackupSchedule(settings)
			}
			if request.Destination != nil {
				printKV("Stored in", describeDestination(settings.Destination.Type, settings.Destination))
			}
			if request.RetentionDays != nil {
				printKV("Kept for", backupRetention(settings.EffectiveRetentionDays))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&flags.bucket, "bucket", "", "Brimble workspace bucket name or ID")
	cmd.Flags().BoolVar(&flags.selectBucket, "select-bucket", false, "Choose a Brimble workspace bucket interactively")
	cmd.Flags().StringVar(&flags.schedule, "schedule", "", "Backup cron expression or default to restore the platform interval")
	cmd.Flags().StringVar(&flags.timezone, "timezone", "", "IANA timezone for the backup schedule, e.g. Africa/Lagos")
	cmd.Flags().StringVar(&flags.endpoint, "endpoint", "", "S3 endpoint URL of your bucket (https)")
	cmd.Flags().StringVar(&flags.bucketName, "bucket-name", "", "Your bucket's name")
	cmd.Flags().StringVar(&flags.region, "region", "", "Your bucket's region")
	cmd.Flags().StringVar(&flags.accessKeyID, "access-key-id", "", "Access key ID for your bucket")
	cmd.Flags().BoolVar(&flags.brimble, "brimble", false, "Restore Brimble-managed backup storage")
	cmd.Flags().IntVar(&flags.retentionDays, "retention-days", 0, "Days Brimble keeps backups (0 for your plan's default)")
	cmd.Flags().BoolVarP(&flags.yes, "yes", "y", false, "Skip confirmation")
	cmd.MarkFlagsRequiredTogether("endpoint", "bucket-name", "access-key-id")
	cmd.MarkFlagsMutuallyExclusive("endpoint", "brimble", "bucket", "select-bucket")
	cmd.MarkFlagsMutuallyExclusive("endpoint", "retention-days", "bucket", "select-bucket")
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
	request.Timezone = f.timezone
	if f.schedule == "default" {
		if f.timezone != "" {
			return request, errors.New("omit --timezone when restoring the default schedule")
		}
		request.Schedule = json.RawMessage("null")
	} else if f.schedule != "" {
		schedule, err := json.Marshal(f.schedule)
		if err != nil {
			return request, err
		}
		request.Schedule = schedule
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
	if f.bucket == "" && !f.selectBucket && request.Destination == nil && request.RetentionDays == nil && request.Schedule == nil && request.Timezone == "" {
		return request, errors.New("choose a schedule, timezone, destination or retention period")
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

func printBackupSchedule(settings client.ClusterBackupSettings) {
	if settings.Schedule != nil {
		printKV("Schedule", *settings.Schedule+" ("+settings.Timezone+")")
	} else if settings.DefaultIntervalSeconds != nil {
		interval := time.Duration(*settings.DefaultIntervalSeconds) * time.Second
		printKV("Schedule", fmt.Sprintf("Every %s (default)", formatSince(interval)))
	}
	if settings.NextRunAt != nil {
		printKV("Next due", *settings.NextRunAt)
	}
}

func printClusterBackups(settings client.ClusterBackupSettings) {
	ui.Title("Cluster backups")
	printBackupSchedule(settings)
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
