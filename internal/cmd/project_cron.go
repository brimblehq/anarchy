package cmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/ui"
)

const (
	cronMaxTimeout    = 24 * time.Hour
	cronMaxRetries    = 10
	cronMaxRetryDelay = time.Hour
)

type cronFlags struct {
	on, off       bool
	schedule      string
	timezone      string
	command       string
	timeout       string
	retries       int
	retryDelay    string
	retryBackoff  string
	skipIfRunning bool
	noDeploy      bool
}

func newProjectCronCmd() *cobra.Command {
	var f cronFlags
	cmd := &cobra.Command{
		Use:   "cron [project]",
		Short: "View or change a project's cron schedule",
		Long: "View or change a project's cron schedule.\n\n" +
			"Without flags it prints the current settings. With flags it saves them and redeploys so they take effect.\n" +
			"Durations accept a unit (30s, 10m, 2h) or a plain number of seconds.",
		Example: "  brimble project cron my-worker\n" +
			"  brimble project cron my-worker --schedule \"0 * * * *\" --timezone Africa/Lagos\n" +
			"  brimble project cron my-api --command \"npm run cleanup\" --timeout 10m\n" +
			"  brimble project cron my-worker --retries 3 --retry-delay 30s --retry-backoff exponential\n" +
			"  brimble project cron my-worker --skip-if-running=false\n" +
			"  brimble project cron my-worker --off",
		Args: cobra.MaximumNArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error {
				projectArg := ""
				if len(args) == 1 {
					projectArg = args[0]
				}
				ref, err := pickProject(ctx, projectArg)
				if err != nil {
					return err
				}

				update, changed, err := f.toUpdate(cmd)
				if err != nil {
					return err
				}
				if !changed {
					settings, err := coreClient.ProjectCronSettings(ctx, ref.ID, cfg.TeamID)
					if err != nil {
						return err
					}
					if jsonOutput() {
						return printResult(settings)
					}
					printCronSettings(ref.Display(), settings)
					return nil
				}

				var result client.ProjectCronUpdateResult
				err = ui.WithSpinner("Updating "+ref.Display()+"…", func() error {
					result, err = coreClient.UpdateProjectCron(ctx, ref.ID, update, cfg.TeamID)
					return err
				})
				if err != nil {
					return err
				}
				if jsonOutput() {
					return printResult(result)
				}
				if result.Deployed {
					ui.Success("Cron settings saved for %s. Redeploy started.", ref.Display())
				} else {
					ui.Success("Cron settings saved for %s", ref.Display())
				}
				printCronSettings(ref.Display(), result.Settings)
				return nil
			})
		},
	}

	cmd.Flags().BoolVar(&f.on, "on", false, "Turn the cron schedule on")
	cmd.Flags().BoolVar(&f.off, "off", false, "Turn the cron schedule off")
	cmd.Flags().StringVar(&f.schedule, "schedule", "", "Cron expression, e.g. \"0 * * * *\"")
	cmd.Flags().StringVar(&f.timezone, "timezone", "", "IANA timezone for the schedule, e.g. Africa/Lagos")
	cmd.Flags().StringVar(&f.command, "command", "", "Command to run on each tick (required for web services)")
	cmd.Flags().StringVar(&f.timeout, "timeout", "", "Stop a run after this long, up to 24h. Use \"default\" to clear it")
	cmd.Flags().IntVar(&f.retries, "retries", 0, "Times to retry a failed run, 0 to 10 (a web service also retries a timed-out run)")
	cmd.Flags().StringVar(&f.retryDelay, "retry-delay", "", "Wait before the first retry, up to 1h")
	cmd.Flags().StringVar(&f.retryBackoff, "retry-backoff", "", "fixed (same delay each time) or exponential (delay doubles, up to 1h)")
	cmd.Flags().BoolVar(&f.skipIfRunning, "skip-if-running", true, "Skip a run while the previous one is still running")
	cmd.Flags().BoolVar(&f.noDeploy, "no-deploy", false, "Save without redeploying; changes apply on the next deploy")
	return cmd
}

func (f cronFlags) toUpdate(cmd *cobra.Command) (client.UpdateProjectCron, bool, error) {
	update := client.UpdateProjectCron{Deploy: !f.noDeploy}
	flags := cmd.Flags()
	changed := false

	if f.on && f.off {
		return update, false, fmt.Errorf("use --on or --off, not both")
	}
	if f.on || f.off {
		enabled := f.on
		update.CronEnabled = &enabled
		changed = true
	}
	if flags.Changed("schedule") {
		schedule := strings.TrimSpace(f.schedule)
		update.CronExpression = &schedule
		changed = true
	}
	if flags.Changed("timezone") {
		timezone := strings.TrimSpace(f.timezone)
		update.CronTimezone = &timezone
		changed = true
	}
	if flags.Changed("command") {
		command := strings.TrimSpace(f.command)
		update.CronCommand = &command
		changed = true
	}
	if flags.Changed("timeout") {
		if strings.EqualFold(strings.TrimSpace(f.timeout), "default") {
			update.ClearCronTimeout = true
		} else {
			seconds, err := parseCronSeconds(f.timeout, "--timeout", cronMaxTimeout)
			if err != nil {
				return update, false, err
			}
			update.CronTimeoutSeconds = &seconds
		}
		changed = true
	}
	if flags.Changed("retries") {
		if f.retries < 0 || f.retries > cronMaxRetries {
			return update, false, fmt.Errorf("--retries must be between 0 and %d", cronMaxRetries)
		}
		retries := f.retries
		update.CronRetries = &retries
		changed = true
	}
	if flags.Changed("retry-delay") {
		seconds, err := parseCronSeconds(f.retryDelay, "--retry-delay", cronMaxRetryDelay)
		if err != nil {
			return update, false, err
		}
		update.CronRetryDelaySeconds = &seconds
		changed = true
	}
	if flags.Changed("retry-backoff") {
		backoff := strings.ToLower(strings.TrimSpace(f.retryBackoff))
		if backoff != "fixed" && backoff != "exponential" {
			return update, false, fmt.Errorf("--retry-backoff must be fixed or exponential")
		}
		update.CronRetryBackoff = &backoff
		changed = true
	}
	if flags.Changed("skip-if-running") {
		skip := f.skipIfRunning
		update.CronSkipIfRunning = &skip
		changed = true
	}
	if !changed && flags.Changed("no-deploy") {
		return update, false, fmt.Errorf("--no-deploy needs a setting to change")
	}
	return update, changed, nil
}

func parseCronSeconds(value, flag string, limit time.Duration) (int, error) {
	text := strings.TrimSpace(value)
	duration, err := time.ParseDuration(text)
	if err != nil {
		seconds, numberErr := strconv.Atoi(text)
		if numberErr != nil {
			return 0, fmt.Errorf("%s must be a duration like 30s, 10m or 2h, got %q", flag, value)
		}
		duration = time.Duration(seconds) * time.Second
	}
	if duration < time.Second || duration > limit {
		return 0, fmt.Errorf("%s must be between 1s and %s", flag, limit)
	}
	if duration%time.Second != 0 {
		return 0, fmt.Errorf("%s must be a whole number of seconds", flag)
	}
	return int(duration / time.Second), nil
}

func printCronSettings(project string, settings client.ProjectCronSettings) {
	ui.Title(project)

	if !settings.CronEnabled {
		printKV("Cron", "off")
		return
	}
	printKV("Cron", "on")
	printKV("Schedule", settings.CronExpression)
	printKV("Timezone", settings.CronTimezone)
	if settings.CronCommand != "" {
		printKV("Command", settings.CronCommand)
	}

	timeout := "default"
	if settings.CronTimeoutSeconds != nil && *settings.CronTimeoutSeconds > 0 {
		timeout = (time.Duration(*settings.CronTimeoutSeconds) * time.Second).String()
	}
	printKV("Timeout", timeout)

	retries := "none"
	if settings.CronRetries > 0 {
		delay := time.Duration(settings.CronRetryDelaySeconds) * time.Second
		retries = fmt.Sprintf("%d, %s apart (%s)", settings.CronRetries, delay, settings.CronRetryBackoff)
	}
	printKV("Retries", retries)

	overlap := "skip a run while the previous one is running"
	if settings.CronSkipIfRunning != nil && !*settings.CronSkipIfRunning {
		overlap = "runs may overlap"
	}
	printKV("Overlap", overlap)
}
