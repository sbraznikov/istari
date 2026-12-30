package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sbraznikov/istari/internal/pipeline"
)

// preflight reads the actual Git configuration without running repository code.
func (w *Workspaces) preflight(ctx context.Context, ws Workspace) (string, error) {
	head, err := gitOut(ctx, ws.Dir, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", err
	}
	hooks, err := gitOut(ctx, ws.Dir, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	if err != nil {
		return "", err
	}
	for _, name := range []string{"pre-commit", "commit-msg", "pre-push"} {
		info, err := os.Stat(filepath.Join(hooks, name))
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("hook %s is not executable", name)
		}
	}
	checks, err := w.checks(ctx, ws.Repo)
	if err != nil {
		return "", err
	}
	note := "\nWorkspace preflight. HEAD " + head + ". Git and the Istari hook wrappers are available. The daemon manages remote access. Do not fetch or request credentials."
	for _, check := range checks.List {
		cmd := strings.Fields(check.Run)
		if len(cmd) == 0 {
			continue
		}
		switch cmd[0] {
		case "node", "go", "npm", "pnpm", "yarn", "python3", "golangci-lint":
			if _, err := exec.LookPath(cmd[0]); err != nil {
				return "", err
			}
		}
		if cmd[0] == "node" {
			if _, err := os.Stat(filepath.Join(ws.Dir, "package-lock.json")); err == nil {
				if _, err := exec.LookPath("npm"); err != nil {
					return "", err
				}
				if _, err := os.Stat(filepath.Join(ws.Dir, "node_modules")); os.IsNotExist(err) && !strings.Contains(note, "node_modules") {
					note += " Local node_modules is absent. Check the repository bootstrap before local tests."
				}
			}
		}
		if check.Name == "mutations" && check.RunsAt(pipeline.AtDelivery) {
			note += " The daemon runs mutation checks at delivery. Never run mutation commands in this worktree."
		}
	}
	return note, nil
}
