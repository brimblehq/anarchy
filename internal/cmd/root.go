package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/brimblehq/anarchy/internal/auth"
	"github.com/brimblehq/anarchy/internal/client"
	"github.com/brimblehq/anarchy/internal/config"
	"github.com/brimblehq/anarchy/internal/output"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"

	flagAPIKey  string
	flagTeam    string
	flagBaseURL string
	flagAuthURL string
	flagOutput  string
	flagTimeout time.Duration
)

var cfg config.Config
var coreClient *client.Core
var authClient *client.Auth

// linked is the project linked to the working directory (nil when none);
// linkRoot is the directory holding its .brimble folder.
var linked *config.Link
var linkRoot string

const (
	groupStart  = "start"
	groupDeploy = "deploy"
	groupManage = "manage"
)

func formatVersion() string {
	if commit == "none" || commit == "" {
		return version
	}
	if date == "unknown" || date == "" {
		return fmt.Sprintf("%s (%s)", version, commit)
	}
	return fmt.Sprintf("%s (%s, %s)", version, commit, date)
}

func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "brimble",
		Short: "Deploy and manage apps on Brimble",
		Long: `Deploy and manage apps on Brimble from your terminal.

Quick start:
  brimble login                 Authenticate with an API key
  brimble link                  Connect this directory to a project
  brimble deploy                Deploy and follow the build
  brimble logs                  Stream live application logs
  brimble init                  Teach coding agents to deploy this project

Inside a linked directory, commands default to the linked project, so
"brimble env list" or "brimble status" need no arguments.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       formatVersion(),
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if isLocalCommand(cmd) {
				return loadConfigOnly()
			}
			return initClients(cmd.Context())
		},
	}

	root.PersistentFlags().StringVar(&flagAPIKey, "api-key", "", "Brimble API key (or BRIMBLE_API_KEY)")
	root.PersistentFlags().StringVar(&flagTeam, "team", "", "Team ID, name or slug (or BRIMBLE_TEAM_ID)")
	root.PersistentFlags().StringVar(&flagBaseURL, "base-url", "", "Core API base URL (or BRIMBLE_CORE_BASE_URL)")
	root.PersistentFlags().StringVar(&flagAuthURL, "auth-url", "", "Auth API base URL (or BRIMBLE_AUTH_BASE_URL)")
	root.PersistentFlags().StringVarP(&flagOutput, "output", "o", "table", "Output format: table|json")
	root.PersistentFlags().DurationVar(&flagTimeout, "timeout", 30*time.Second, "HTTP request timeout")

	root.AddGroup(
		&cobra.Group{ID: groupStart, Title: "Getting started:"},
		&cobra.Group{ID: groupDeploy, Title: "Deploy & observe:"},
		&cobra.Group{ID: groupManage, Title: "Manage resources:"},
	)

	add := func(group string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = group
			root.AddCommand(c)
		}
	}

	add(groupStart,
		newLoginCmd(), newLogoutCmd(), newWhoamiCmd(),
		newLinkCmd(), newUnlinkCmd(), newInitCmd(), newMCPCmd(),
	)
	add(groupDeploy,
		newDeployCmd(), newStatusCmd(), newOpenCmd(), newLogCmd(), newSSHCmd(),
	)
	add(groupManage,
		newProjectCmd(), newDatabaseCmd(), newVolumeCmd(), newClusterCmd(), newConfigCmd(), newEnvCmd(), newDomainCmd(), newEnvironmentCmd(),
		newTeamCmd(), newMetaCmd(), newAuthCmd(), newUpgradeCmd(), newCICmd(), newNodeCmd(),
	)
	root.SetHelpCommandGroupID(groupManage)
	root.SetCompletionCommandGroupID(groupManage)

	return root
}

// isLocalCommand reports commands that work without an API key.
func isLocalCommand(cmd *cobra.Command) bool {
	name := cmd.Name()
	parent := ""
	if cmd.Parent() != nil {
		parent = cmd.Parent().Name()
	}
	switch {
	case parent == "auth" && (name == "login" || name == "logout"):
		return true
	case parent == "brimble" && (name == "login" || name == "logout" || name == "unlink" || name == "init" || name == "mcp" || name == "upgrade"):
		return true
	case parent == "mcp":
		return true
	case name == "help" || name == "brimble" || name == "completion" || parent == "completion":
		return true
	}
	return false
}

func loadConfigOnly() error {
	if wd, err := os.Getwd(); err == nil {
		link, root, ok, err := config.FindLink(wd)
		if err != nil {
			return err
		}
		if ok {
			linked, linkRoot = &link, root
		}
	}

	linkTeam := ""
	if linked != nil {
		linkTeam = linked.TeamID
	}

	var err error
	cfg, err = config.Load(config.Overrides{
		APIKey:      flagAPIKey,
		TeamID:      flagTeam,
		LinkTeamID:  linkTeam,
		CoreBaseURL: flagBaseURL,
		AuthBaseURL: flagAuthURL,
		Output:      flagOutput,
		Timeout:     flagTimeout,
	})
	return err
}

func initClients(ctx context.Context) error {
	if err := loadConfigOnly(); err != nil {
		return err
	}
	if cfg.APIKey == "" {
		return fmt.Errorf("not logged in — run `brimble login` (or set BRIMBLE_API_KEY)")
	}

	// --team accepts a name or slug; Core needs the ID.
	if cfg.TeamID != "" && !isObjectID(cfg.TeamID) {
		buildClients(auth.Credentials{APIKey: cfg.APIKey})
		teams, err := loadTeams(ctx)
		if err != nil {
			return friendlyError(err)
		}
		t, ok := findTeam(teams, cfg.TeamID)
		if !ok {
			return fmt.Errorf("team %q not found — see `brimble team list`", cfg.TeamID)
		}
		cfg.TeamID, cfg.TeamName = t.ID, t.Name
	}

	buildClients(auth.Credentials{APIKey: cfg.APIKey, TeamID: cfg.TeamID})
	return nil
}

func buildClients(creds auth.Credentials) {
	ua := "brimble-cli/" + version
	coreClient = client.NewCore(cfg.CoreBaseURL, cfg.Timeout, creds, ua)
	authClient = client.NewAuth(cfg.AuthBaseURL, cfg.Timeout, creds, ua)
}

func printResult(data any) error {
	return output.Print(os.Stdout, cfg.Output, data)
}

func jsonOutput() bool {
	return cfg.Output == "json"
}

func run(fn func(ctx context.Context) error) {
	if err := fn(context.Background()); err != nil {
		exitWithError(err)
	}
}

// Execute runs the CLI and returns the process exit code.
func Execute() int {
	restoreSignals()
	root := NewRoot()
	notice := startUpdateNotice(root, os.Args[1:])
	if err := root.Execute(); err != nil {
		exitWithError(err)
	}
	notice()
	return 0
}

// restoreSignals makes Ctrl+C and SIGTERM stop the program again. The Engine.IO client used for live logs takes over
// these signals when the program starts: a command that had run for a few seconds ignored the first one, and so did the
// node agent. Commands that shut down gracefully register their own handler later.
func restoreSignals() {
	signal.Reset(os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
}

func exitWithError(err error) {
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(coded.ExitCode())
	}
	switch {
	case errors.Is(err, errAborted):
		os.Exit(0)
	case errors.Is(err, huh.ErrUserAborted):
		fmt.Fprintln(os.Stderr)
		os.Exit(130)
	}
	ui.Fail(friendlyError(err))
}

// apiKeyPermissionMarker is how Core starts the message when the key, not the team role, is what lacks a permission.
const apiKeyPermissionMarker = "API key lacks required permission"

// friendlyError adds a next step to errors users can act on.
func friendlyError(err error) error {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusUnauthorized:
			return fmt.Errorf("%w\n  Your API key is invalid or expired — run `brimble login` to use a new one", err)
		case http.StatusForbidden:
			if strings.Contains(apiErr.Message, apiKeyPermissionMarker) {
				return fmt.Errorf("%w\n  An API key keeps the permissions it was created with. Create one that includes this permission, then run `brimble login`", err)
			}
			return fmt.Errorf("%w\n  Your API key or team role lacks permission for this action", err)
		}
	}
	if clean := sanitizeNetworkError(err); clean != nil {
		return clean
	}
	return err
}

// sanitizeNetworkError rewrites a failed TCP connection so it names the host
// and the reason without exposing the raw socket addresses Go embeds in
// net.OpError (for example "172.16.0.2:53583->34.36.222.221:443"). It returns
// nil for errors that are not connection failures.
func sanitizeNetworkError(err error) error {
	var opErr *net.OpError
	// A local port that can't be opened isn't a failed connection, and its message already says what to do.
	if !errors.As(err, &opErr) || opErr.Op == "listen" {
		return nil
	}

	reason := opErr.Err.Error()
	var sysErr *os.SyscallError
	if errors.As(opErr.Err, &sysErr) {
		reason = sysErr.Err.Error()
	}

	var uerr *url.Error
	if errors.As(err, &uerr) {
		if u, e := url.Parse(uerr.URL); e == nil && u.Host != "" {
			return fmt.Errorf("could not reach %s: %s", u.Host, reason)
		}
	}
	return fmt.Errorf("connection failed: %s", reason)
}

// confirmOrAbort asks before an action. It returns false when the user
// declines; without a TTY it requires --yes for destructive actions.
func confirmOrAbort(yes bool, prompt string, destructive bool) (bool, error) {
	if yes {
		return true, nil
	}
	if !ui.IsInteractive() {
		if destructive {
			return false, fmt.Errorf("refusing to continue without --yes in a non-interactive shell")
		}
		return true, nil
	}
	ok, err := ui.Confirm(prompt, !destructive)
	if err != nil {
		return false, err
	}
	if !ok {
		ui.Muted("Aborted")
	}
	return ok, nil
}

// debugf prints a trace line to stderr when BRIMBLE_DEBUG is set; nil otherwise.
var debugf = func() func(string, ...any) {
	if os.Getenv("BRIMBLE_DEBUG") == "" {
		return nil
	}
	return func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "[debug] "+format+"\n", args...)
	}
}()
