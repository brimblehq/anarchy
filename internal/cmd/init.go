package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/brimblehq/anarchy/internal/agents"
	"github.com/brimblehq/anarchy/internal/ui"
	"github.com/spf13/cobra"
)

type initResult struct {
	File    string `json:"file"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

func newInitCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "init [agent...]",
		Short: "Set up this project so coding agents deploy it to Brimble",
		Long: `Set up this project so coding agents know to use Brimble.

Adds a Brimble section to AGENTS.md and CLAUDE.md, and Brimble's MCP server to
the project's config for each coding agent found on this machine. Name agents
to choose them yourself. Then "deploy this" is all you need to say.

The files hold no secrets: commit them and your team gets the same setup. Run
it again any time to update them. The rest of each file is left alone.

Supported: ` + strings.Join(agents.ProjectIDs(), ", ") + `. For other agents, use "brimble mcp".`,
		Example: `  brimble init
  brimble init claude-code cursor`,
		Run: func(cmd *cobra.Command, args []string) {
			run(func(ctx context.Context) error { return runInit(args) })
		},
	}
}

func runInit(args []string) error {
	env, err := agents.LocalEnv(runtime.GOOS)
	if err != nil {
		return err
	}
	root, err := projectRoot(env.Home)
	if err != nil {
		return err
	}
	targets, err := projectAgents(env, args)
	if err != nil {
		return err
	}

	files, err := agents.WriteInstructions(root)
	if err != nil {
		return err
	}
	var results []initResult
	for _, file := range files {
		results = append(results, reportInitFile(root, file))
	}

	teamID := ""
	if linked != nil {
		teamID = linked.TeamID
	}
	var nexts []string
	for _, target := range targets {
		file, err := target.ConnectProject(root, teamID)
		if err != nil {
			results = append(results, initResult{File: relativeTo(root, file.Path), Status: "failed", Message: err.Error()})
			if !jsonOutput() {
				ui.Error("%s: %s", target.Name, err)
				ui.Hint("Run `brimble mcp %s` to connect it on this machine instead", target.ID)
			}
			continue
		}
		results = append(results, reportInitFile(root, file))
		nexts = append(nexts, target.Name+": "+target.NextOAuth)
	}

	if jsonOutput() {
		return printResult(results)
	}
	printInitNextSteps(nexts)
	return nil
}

func projectRoot(home string) (string, error) {
	root := linkRoot
	if linked == nil {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		root = wd
	}
	if root == home {
		return "", fmt.Errorf("this is your home folder — run `brimble init` inside a project")
	}
	return root, nil
}

func projectAgents(env agents.Env, args []string) ([]agents.Agent, error) {
	var targets []agents.Agent
	if len(args) == 0 {
		for _, agent := range agents.All() {
			if agent.SupportsProject() && agent.Installed(env) {
				targets = append(targets, agent)
			}
		}
		return targets, nil
	}
	for _, arg := range args {
		agent, ok := agents.Find(arg)
		if !ok {
			return nil, fmt.Errorf("unknown agent %q — supported: %s", arg, strings.Join(agents.ProjectIDs(), ", "))
		}
		if !agent.SupportsProject() {
			return nil, fmt.Errorf("%s can't be set up per project — run `brimble mcp %s` instead", agent.Name, agent.ID)
		}
		targets = append(targets, agent)
	}
	return targets, nil
}

func reportInitFile(root string, file agents.Result) initResult {
	result := initResult{File: relativeTo(root, file.Path), Status: "unchanged"}
	if file.Changed {
		result.Status = "updated"
	}
	if !jsonOutput() {
		ui.Success("%s %s", result.File, ui.Dim(result.Status))
	}
	return result
}

func relativeTo(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return rel
}

func printInitNextSteps(nexts []string) {
	fmt.Fprintln(os.Stderr)
	ui.Info("Next steps")
	if linked == nil {
		ui.Hint("• Run `brimble link`, then `brimble init` again, so agents know which project and team to use")
	}
	for _, next := range nexts {
		ui.Hint("• %s", next)
	}
	if len(nexts) == 0 {
		ui.Hint("• No supported coding agent was connected. Name one, e.g. `brimble init cursor`")
	}
	ui.Hint("• Commit these files so your team gets the same setup")
	fmt.Fprintln(os.Stderr)
	ui.Hint("Then tell your agent: “Deploy this”")
}
