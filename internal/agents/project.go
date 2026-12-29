package agents

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	AgentsFile = "AGENTS.md"
	ClaudeFile = "CLAUDE.md"

	agentsImport     = "@" + AgentsFile
	instructionsHead = "<!-- brimble:start -->"
	instructionsTail = "<!-- brimble:end -->"
)

//go:embed instructions.md
var instructions string

func (a Agent) SupportsProject() bool { return a.projectPath != "" }

func ProjectIDs() []string {
	var out []string
	for _, a := range All() {
		if a.SupportsProject() {
			out = append(out, a.ID)
		}
	}
	return out
}

func (a Agent) ConnectProject(root, teamID string) (Result, error) {
	opts := Options{URL: DefaultURL, TeamID: teamID}
	path := filepath.Join(root, a.projectPath)
	if a.kind == kindCodex {
		changed, err := codexServer{path: path, name: ServerName}.write(&codexEntry{URL: opts.URL, Headers: opts.headers()})
		return Result{Changed: changed, Path: path}, err
	}
	entry := a.entry(opts)
	changed, err := jsonServer{path: path, serversKey: a.serversKey, name: ServerName}.write(&entry)
	return Result{Changed: changed, Path: path}, err
}

func WriteInstructions(root string) ([]Result, error) {
	agentsMD, err := writeSection(filepath.Join(root, AgentsFile))
	if err != nil {
		return nil, err
	}
	claudeMD, err := writeClaudeFile(agentsMD.Path, filepath.Join(root, ClaudeFile))
	if err != nil {
		return nil, err
	}
	return []Result{agentsMD, claudeMD}, nil
}

func writeClaudeFile(agentsPath, path string) (Result, error) {
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Result{Changed: true, Path: path}, os.WriteFile(path, []byte(agentsImport+"\n"), 0o644)
	}
	if err != nil {
		return Result{}, err
	}
	if strings.Contains(string(content), agentsImport) || sameFile(agentsPath, path) {
		return Result{Path: path}, nil
	}
	return writeSection(path)
}

func sameFile(a, b string) bool {
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

func writeSection(path string) (Result, error) {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Result{}, err
	}
	content := string(b)
	section := instructionsHead + "\n" + instructions + instructionsTail

	updated := section + "\n"
	before, rest, found := strings.Cut(content, instructionsHead)
	if found {
		_, after, closed := strings.Cut(rest, instructionsTail)
		if !closed {
			return Result{}, fmt.Errorf("%s has %s without %s; fix or remove it, then run this again", path, instructionsHead, instructionsTail)
		}
		updated = before + section + after
	} else if strings.TrimSpace(content) != "" {
		updated = strings.TrimRight(content, "\n") + "\n\n" + section + "\n"
	}

	if updated == content {
		return Result{Path: path}, nil
	}
	return Result{Changed: true, Path: path}, os.WriteFile(path, []byte(updated), 0o644)
}
