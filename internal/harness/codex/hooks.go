package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/harness"
	"mvdan.cc/sh/v3/syntax"
)

// ReadHook translates Codex tool input and checks the run's command set.
// Unknown tools are refused because they could bypass the set (spec 7.3).
func (h *Harness) ReadHook(raw []byte) (harness.HookCall, error) {
	var in struct {
		Tool  string `json:"tool_name"`
		Cwd   string `json:"cwd"`
		Input struct {
			Command string `json:"command"`
			Workdir string `json:"workdir"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return harness.HookCall{}, fmt.Errorf("codex: read hook: %w", err)
	}
	call := harness.HookCall{Cwd: in.Cwd}
	if call.Cwd == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return call, fmt.Errorf("codex: read working directory: %w", err)
		}
		call.Cwd = cwd
	}
	var policy harness.Permissions
	if raw := os.Getenv("ISTARI_CODEX_PERMISSIONS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &policy); err != nil {
			return call, fmt.Errorf("codex: read permissions: %w", err)
		}
	}
	switch in.Tool {
	case "Bash":
		if in.Input.Command == "" {
			return call, fmt.Errorf("codex: shell command is empty")
		}
		if os.Getenv("ISTARI_CODEX_PERMISSIONS") != "" {
			if err := checkCommand(in.Input.Command, policy.Commands); err != nil {
				return call, err
			}
		}
		call.Command = in.Input.Command
		if in.Input.Workdir != "" {
			call.Cwd = in.Input.Workdir
		}
	case "apply_patch":
		patch := in.Input.Command
		if !strings.HasPrefix(patch, "*** Begin Patch\n") || !strings.HasSuffix(strings.TrimSpace(patch), "*** End Patch") {
			return call, fmt.Errorf("codex: invalid patch")
		}
		for _, line := range strings.Split(patch, "\n") {
			for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
				if path, ok := strings.CutPrefix(line, prefix); ok {
					if path == "" {
						return call, fmt.Errorf("codex: patch path is empty")
					}
					if os.Getenv("ISTARI_CODEX_PERMISSIONS") != "" {
						if err := checkPath(patchPath(call.Cwd, path), policy); err != nil {
							return call, err
						}
					}
					call.Paths = append(call.Paths, path)
				}
			}
		}
		if len(call.Paths) == 0 {
			return call, fmt.Errorf("codex: patch has no file paths")
		}
	case "update_plan", "view_image":
	default:
		return call, fmt.Errorf("codex: tool %q is not in this run's permission set; use shell commands or apply_patch", in.Tool)
	}
	return call, nil
}

// checkCommand accepts literal commands only. In particular a command
// substitution must not hide a second command behind an allowed prefix.
func checkCommand(command string, allowed []harness.Command) error {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return fmt.Errorf("codex: parse command: %w", err)
	}
	var refused error
	syntax.Walk(file, func(node syntax.Node) bool {
		if refused != nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.File, *syntax.BinaryCmd:
		case *syntax.Stmt:
			if len(n.Redirs) > 0 || n.Background || n.Negated {
				refused = fmt.Errorf("codex: redirects, background commands and negation are refused; use apply_patch for writes")
				return false
			}
		case *syntax.CallExpr:
			if len(n.Assigns) > 0 || len(n.Args) == 0 {
				refused = fmt.Errorf("codex: shell assignments are refused")
				return false
			}
			var words []string
			for _, arg := range n.Args {
				word, ok := literal(arg.Parts)
				if !ok {
					refused = fmt.Errorf("codex: shell expansions are refused; use literal arguments")
					return false
				}
				words = append(words, word)
			}
			permitted := false
			for _, c := range allowed {
				prefix := strings.Fields(c.Words)
				if len(words) >= len(prefix) && slices.Equal(words[:len(prefix)], prefix) && (!c.Exact || len(words) == len(prefix)) {
					permitted = true
				}
			}
			// These commands supply the read tools of the permission set. Refuse
			// options that execute a program or load a user configuration.
			switch words[0] {
			case "cat", "ls", "pwd":
				permitted = true
			case "rg":
				permitted = true
				for _, word := range words[1:] {
					if strings.HasPrefix(word, "--pre") || strings.HasPrefix(word, "--hostname-bin") {
						permitted = false
					}
				}
			}
			if !permitted {
				refused = fmt.Errorf("codex: command %q is not in this run's permission set", strings.Join(words, " "))
			}
			return false
		default:
			if node != nil {
				refused = fmt.Errorf("codex: this shell syntax is refused; use literal commands")
			}
			return false
		}
		return refused == nil
	})
	return refused
}

func literal(parts []syntax.WordPart) (string, bool) {
	var b strings.Builder
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			s, ok := literal(p.Parts)
			if !ok {
				return "", false
			}
			b.WriteString(s)
		default:
			return "", false
		}
	}
	return b.String(), true
}

// patchPath resolves a patch path from its working directory.
func patchPath(cwd, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(cwd, path)
}

// checkPath restricts file edits before the shared git guard checks them.
func checkPath(path string, policy harness.Permissions) error {
	resolved := resolve(path)
	for _, part := range strings.Split(filepath.ToSlash(resolved), "/") {
		if part == ".git" || strings.HasSuffix(part, ".git") {
			return fmt.Errorf("codex: %s is inside a git directory", path)
		}
	}
	for _, dir := range policy.ReadDirs {
		if inside(resolved, resolve(dir)) {
			return fmt.Errorf("codex: %s is in a read-only directory", path)
		}
	}
	for _, file := range policy.Files {
		if resolved == resolve(file) {
			return nil
		}
	}
	if policy.WriteWorktree && os.Getenv("ISTARI_WORKTREE") != "" && inside(resolved, resolve(os.Getenv("ISTARI_WORKTREE"))) {
		return nil
	}
	return fmt.Errorf("codex: %s is outside the run's write permissions", path)
}

func inside(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// resolve checks existing ancestors too, so a new file under a symlink is checked.
func resolve(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(resolve(parent), filepath.Base(path))
}
