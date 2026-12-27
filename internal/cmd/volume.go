package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/spf13/cobra"
)

const (
	hoursPerDay      = 24
	maxRetentionDays = 30
)

func newVolumeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "volume",
		Aliases: []string{"volumes"},
		Short:   "List volumes and manage their snapshots",
		Long: `List persistent volumes and manage their snapshots.

A snapshot saves a volume as it is at a point in time. Creating a volume from
a snapshot and rolling a project back to one are done in the dashboard.`,
	}
	cmd.AddCommand(newVolumeListCmd())
	cmd.AddCommand(newVolumeSnapshotsCmd())
	cmd.AddCommand(newVolumeSnapshotCmd())
	cmd.AddCommand(newVolumeScheduleCmd())
	return cmd
}

func loadVolumes(ctx context.Context) ([]client.Volume, error) {
	var volumes []client.Volume
	err := ui.WithSpinner("Loading volumes…", func() error {
		var err error
		volumes, err = coreClient.ListVolumes(ctx, cfg.TeamID)
		return err
	})
	return volumes, err
}

func findVolume(ctx context.Context, nameOrID string) (client.Volume, error) {
	volumes, err := loadVolumes(ctx)
	if err != nil {
		return client.Volume{}, err
	}
	for _, v := range volumes {
		if v.ID == nameOrID || v.Name == nameOrID {
			return v, nil
		}
	}
	return client.Volume{}, fmt.Errorf("no volume named %q%s", nameOrID, teamSuffix())
}

func loadVolumeSnapshots(ctx context.Context, volume client.Volume) (client.VolumeSnapshotList, error) {
	var list client.VolumeSnapshotList
	err := ui.WithSpinner("Loading snapshots…", func() error {
		var err error
		list, err = coreClient.ListVolumeSnapshots(ctx, volume.ID, cfg.TeamID)
		return err
	})
	return list, err
}

func findVolumeSnapshot(ctx context.Context, volume client.Volume, nameOrID string) (client.VolumeSnapshot, error) {
	list, err := loadVolumeSnapshots(ctx, volume)
	if err != nil {
		return client.VolumeSnapshot{}, err
	}
	for _, s := range list.Data {
		if s.ID == nameOrID || s.Name == nameOrID {
			return s, nil
		}
	}
	return client.VolumeSnapshot{}, fmt.Errorf("volume %s has no snapshot named %q", volume.Name, nameOrID)
}

func volumeAttachment(v client.Volume) string {
	if v.AttachedProjectID != "" {
		return "project"
	}
	if v.AttachedSandboxID != "" {
		return "sandbox"
	}
	return "detached"
}

func newVolumeListCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List volumes",
		Args:    cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				volumes, err := loadVolumes(ctx)
				if err != nil {
					return err
				}
				if jsonOutput() {
					return printResult(volumes)
				}
				ui.Title("Volumes" + teamSuffix())
				if len(volumes) == 0 {
					ui.Muted("  No volumes yet")
					fmt.Fprintln(os.Stdout)
					return nil
				}
				rows := make([][]string, 0, len(volumes))
				for _, v := range volumes {
					region := ""
					if v.Region != nil {
						region = v.Region.Name
					}
					rows = append(rows, []string{v.Name, v.Type, fmt.Sprintf("%d GB", v.Size), region, volumeAttachment(v), formatAgo(v.CreatedAt)})
				}
				ui.Table([]string{"NAME", "TYPE", "SIZE", "REGION", "ATTACHED", "CREATED"}, rows)
				fmt.Fprintln(os.Stdout)
				return nil
			})
		},
	}
}

func snapshotStatus(status string) string {
	label := "● " + strings.ToUpper(status[:min(1, len(status))]) + status[min(1, len(status)):]
	switch status {
	case "ready":
		return ui.Green(label)
	case "failed":
		return ui.Red(label)
	case "creating", "deleting":
		return ui.Yellow(label)
	}
	return ui.Dim(label)
}

func snapshotBillableSize(s client.VolumeSnapshot) string {
	if s.Status == "failed" || s.Status == "creating" {
		return "not measured"
	}
	if !s.Billable {
		return "not billed yet"
	}
	if s.BillableSizeBytes == nil {
		return "measuring"
	}
	return formatBytes(float64(*s.BillableSizeBytes))
}

func snapshotExpiry(s client.VolumeSnapshot) string {
	t, ok := parseTime(s.ExpiresAt)
	if !ok {
		return "never"
	}
	return t.Local().Format("Jan 2, 2006")
}

func printVolumeSchedule(schedule client.VolumeSnapshotSchedule) {
	if !schedule.Enabled {
		printKV("Daily snapshots", "off")
	} else {
		printKV("Daily snapshots", fmt.Sprintf("on · %02d:00 UTC · kept %s", schedule.HourUTC, daysLabel(schedule.RetentionDays)))
		printKV("Next run", formatInstant(schedule.NextRunAt))
	}
	printKV("Last run", schedule.LastError)
}

func daysLabel(days int) string {
	if days == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", days)
}

func newVolumeSnapshotsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "snapshots <volume>",
		Short: "List a volume's snapshots and its daily schedule",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				volume, err := findVolume(ctx, args[0])
				if err != nil {
					return err
				}
				list, err := loadVolumeSnapshots(ctx, volume)
				if err != nil {
					return err
				}
				if jsonOutput() {
					return printResult(list)
				}
				ui.Title(volume.Name + " · snapshots")
				printVolumeSchedule(list.Schedule)
				printKV("Billable storage", formatBytes(float64(list.BillableSizeBytes)))
				fmt.Fprintln(os.Stdout)
				if len(list.Data) == 0 {
					ui.Muted("  No snapshots yet")
					fmt.Fprintln(os.Stdout)
					return nil
				}
				rows := make([][]string, 0, len(list.Data))
				for _, s := range list.Data {
					rows = append(rows, []string{s.Name, s.Source, snapshotStatus(s.Status), snapshotBillableSize(s), snapshotExpiry(s), formatAgo(s.CreatedAt)})
				}
				ui.Table([]string{"NAME", "SOURCE", "STATUS", "BILLABLE", "EXPIRES", "CREATED"}, rows)
				for _, s := range list.Data {
					if s.FailureReason != "" {
						ui.Muted("  %s failed: %s", s.Name, truncate(s.FailureReason, 120))
					}
				}
				fmt.Fprintln(os.Stdout)
				return nil
			})
		},
	}
}

func newVolumeSnapshotCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Take, delete or set the expiry of a snapshot",
	}
	cmd.AddCommand(newVolumeSnapshotCreateCmd())
	cmd.AddCommand(newVolumeSnapshotDeleteCmd())
	cmd.AddCommand(newVolumeSnapshotExpireCmd())
	return cmd
}

func defaultSnapshotName(now time.Time) string {
	return now.Format("snap-2006-01-02-1504")
}

func newVolumeSnapshotCreateCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "create <volume>",
		Short: "Take a snapshot of a volume as it is right now",
		Long: `Take a snapshot of a volume as it is right now. If an app is writing to the
volume, the snapshot can hold unfinished writes. It is not a database backup.`,
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				volume, err := findVolume(ctx, args[0])
				if err != nil {
					return err
				}
				if name == "" {
					name = defaultSnapshotName(time.Now())
				}
				var snapshot client.VolumeSnapshot
				err = ui.WithSpinner("Starting snapshot…", func() error {
					var err error
					snapshot, err = coreClient.CreateVolumeSnapshot(ctx, volume.ID, name, cfg.TeamID)
					return err
				})
				if err != nil {
					return err
				}
				if jsonOutput() {
					return printResult(snapshot)
				}
				ui.Success("Snapshot %s of %s started", snapshot.Name, volume.Name)
				ui.Hint("brimble volume snapshots %s", volume.Name)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Snapshot name: lowercase letters, numbers and hyphens, up to 40 characters")
	return cmd
}

func newVolumeSnapshotDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <volume> <snapshot>",
		Short: "Permanently delete a snapshot",
		Args:  cobra.ExactArgs(2),
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				volume, err := findVolume(ctx, args[0])
				if err != nil {
					return err
				}
				snapshot, err := findVolumeSnapshot(ctx, volume, args[1])
				if err != nil {
					return err
				}
				ok, err := confirmOrAbort(yes, fmt.Sprintf("Delete snapshot %s of %s? This cannot be undone.", snapshot.Name, volume.Name), true)
				if err != nil || !ok {
					return err
				}
				err = ui.WithSpinner("Deleting snapshot…", func() error {
					return coreClient.DeleteVolumeSnapshot(ctx, volume.ID, snapshot.ID, cfg.TeamID)
				})
				if err != nil {
					return err
				}
				ui.Success("Snapshot %s deleted", snapshot.Name)
				return nil
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the confirmation prompt")
	return cmd
}

func snapshotExpiryFromFlags(days int, never bool, now time.Time) (*string, error) {
	if never && days > 0 {
		return nil, fmt.Errorf("use either --in-days or --never, not both")
	}
	if never {
		return nil, nil
	}
	if days <= 0 {
		return nil, fmt.Errorf("set --in-days to a number of days, or --never")
	}
	expiresAt := now.Add(time.Duration(days) * hoursPerDay * time.Hour).UTC().Format(time.RFC3339)
	return &expiresAt, nil
}

func newVolumeSnapshotExpireCmd() *cobra.Command {
	var days int
	var never bool
	cmd := &cobra.Command{
		Use:   "expire <volume> <snapshot>",
		Short: "Set or clear the date a snapshot is deleted on its own",
		Long: `Set or clear the date a snapshot is deleted on its own. A scheduled snapshot
changed here is no longer managed by the volume's daily schedule.`,
		Args: cobra.ExactArgs(2),
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				expiresAt, err := snapshotExpiryFromFlags(days, never, time.Now())
				if err != nil {
					return err
				}
				volume, err := findVolume(ctx, args[0])
				if err != nil {
					return err
				}
				snapshot, err := findVolumeSnapshot(ctx, volume, args[1])
				if err != nil {
					return err
				}
				var updated client.VolumeSnapshot
				err = ui.WithSpinner("Saving expiry…", func() error {
					var err error
					updated, err = coreClient.SetVolumeSnapshotExpiry(ctx, volume.ID, snapshot.ID, expiresAt, cfg.TeamID)
					return err
				})
				if err != nil {
					return err
				}
				if jsonOutput() {
					return printResult(updated)
				}
				ui.Success("Snapshot %s expires: %s", updated.Name, snapshotExpiry(updated))
				return nil
			})
		},
	}
	cmd.Flags().IntVar(&days, "in-days", 0, "Delete the snapshot this many days from now")
	cmd.Flags().BoolVar(&never, "never", false, "Keep the snapshot until it is deleted by hand")
	return cmd
}

func newVolumeScheduleCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Show or change a volume's daily snapshot",
	}
	cmd.AddCommand(newVolumeScheduleShowCmd())
	cmd.AddCommand(newVolumeScheduleSetCmd())
	cmd.AddCommand(newVolumeScheduleOffCmd())
	return cmd
}

func newVolumeScheduleShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <volume>",
		Short: "Show a volume's daily snapshot schedule",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				volume, err := findVolume(ctx, args[0])
				if err != nil {
					return err
				}
				list, err := loadVolumeSnapshots(ctx, volume)
				if err != nil {
					return err
				}
				if jsonOutput() {
					return printResult(list.Schedule)
				}
				ui.Title(volume.Name + " · snapshot schedule")
				printVolumeSchedule(list.Schedule)
				fmt.Fprintln(os.Stdout)
				return nil
			})
		},
	}
}

func scheduleInputFromFlags(cmd *cobra.Command, hour, keep int) (client.VolumeSnapshotScheduleInput, error) {
	input := client.VolumeSnapshotScheduleInput{Enabled: true}
	if cmd.Flags().Changed("hour") {
		if hour < 0 || hour >= hoursPerDay {
			return input, fmt.Errorf("--hour must be between 0 and 23 (UTC)")
		}
		input.HourUTC = &hour
	}
	if cmd.Flags().Changed("keep-days") {
		if keep < 1 || keep > maxRetentionDays {
			return input, fmt.Errorf("--keep-days must be between 1 and %d", maxRetentionDays)
		}
		input.RetentionDays = &keep
	}
	return input, nil
}

func saveVolumeSchedule(ctx context.Context, volumeName string, input client.VolumeSnapshotScheduleInput) error {
	volume, err := findVolume(ctx, volumeName)
	if err != nil {
		return err
	}
	var schedule client.VolumeSnapshotSchedule
	err = ui.WithSpinner("Saving schedule…", func() error {
		var err error
		schedule, err = coreClient.SetVolumeSnapshotSchedule(ctx, volume.ID, input, cfg.TeamID)
		return err
	})
	if err != nil {
		return err
	}
	if jsonOutput() {
		return printResult(schedule)
	}
	ui.Success("Snapshot schedule saved for %s", volume.Name)
	printVolumeSchedule(schedule)
	return nil
}

func newVolumeScheduleSetCmd() *cobra.Command {
	var hour, keep int
	var yes bool
	cmd := &cobra.Command{
		Use:   "set <volume>",
		Short: "Turn on a volume's daily snapshot, or change its time and retention",
		Long: `Turn on a volume's daily snapshot, or change its time and retention.

Each scheduled snapshot is deleted --keep-days after it was taken. Lowering
--keep-days re-dates the scheduled snapshots the volume already has, so some
can be deleted within the hour. Snapshots you took yourself are never touched.`,
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				input, err := scheduleInputFromFlags(cmd, hour, keep)
				if err != nil {
					return err
				}
				if input.RetentionDays != nil {
					prompt := fmt.Sprintf("Keep scheduled snapshots of %s for %s? Scheduled snapshots older than that are deleted within the hour.", args[0], daysLabel(keep))
					ok, err := confirmOrAbort(yes, prompt, true)
					if err != nil || !ok {
						return err
					}
				}
				return saveVolumeSchedule(ctx, args[0], input)
			})
		},
	}
	cmd.Flags().IntVar(&hour, "hour", 0, "Hour of the day, in UTC, the snapshot is taken (0-23)")
	cmd.Flags().IntVar(&keep, "keep-days", 0, "Days each scheduled snapshot is kept (1-30)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the confirmation asked when --keep-days is set")
	return cmd
}

func newVolumeScheduleOffCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "off <volume>",
		Short: "Turn off a volume's daily snapshot",
		Long:  `Turn off a volume's daily snapshot. Scheduled snapshots it already took are kept until they expire.`,
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				return saveVolumeSchedule(ctx, args[0], client.VolumeSnapshotScheduleInput{Enabled: false})
			})
		},
	}
}
