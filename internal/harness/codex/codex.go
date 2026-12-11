// Package codex runs Codex CLI without a terminal (spec section 7.3).
package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/harness"
)

// Name is the harness name in the installation config.
const Name = "codex"

// Options configures the adapter.
type Options struct {
	Binary  string // empty: codex from PATH
	AuthDir string // empty: the user Codex home; tests use an empty directory
}

// Harness starts a Codex process for each run.
type Harness struct {
	binary  string
	authDir string
}

func init() {
	harness.Register(New(Options{}))
	harness.RegisterDefaults(Name, DefaultProfiles())
}

// New returns a Codex adapter.
func New(opts Options) *Harness {
	if opts.Binary == "" {
		opts.Binary = "codex"
	}
	return &Harness{binary: opts.Binary, authDir: opts.AuthDir}
}

// Name implements harness.Harness.
func (h *Harness) Name() string { return Name }

// DefaultProfiles returns the role settings of this adapter.
func DefaultProfiles() map[string]harness.Profile {
	read := []harness.Command{{Words: "istari"}, {Words: "git log"}, {Words: "git diff"}, {Words: "git show"}}
	out := map[string]harness.Profile{}
	for _, role := range []string{"refiner", "planner", "reviewer", "implementer"} {
		p := harness.Permissions{Commands: slices.Clone(read)}
		if role == "reviewer" {
			p.Commands = append(p.Commands, harness.Command{Words: "git fetch origin main", Exact: true})
		}
		if role == "implementer" {
			p = harness.Permissions{WriteWorktree: true, Commands: []harness.Command{{Words: "istari"}, {Words: "git"}}}
		}
		out[role] = harness.Profile{Harness: Name, Model: "gpt-6.1-sol", ReasoningEffort: "medium", Permissions: p}
	}
	return out
}

// RunsGuard reports whether Start installs the guard before tool calls.
func (h *Harness) RunsGuard() bool { return true }

// RefusalNote explains this adapter's command restrictions.
func (h *Harness) RefusalNote() string {
	return "Run commands with literal arguments. Shell substitutions, assignments and redirects are refused. Use apply_patch to write files, including $ISTARI_RESULT. You may use cat, ls, pwd and rg to read files. A refused command does not prevent an istari command from running."
}

// Check verifies the CLI version that supplies shell, patch and usage hooks.
func (h *Harness) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.binary, "--version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("codex: run %s --version: %w", h.binary, err)
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "codex-cli %d.%d.%d", &major, &minor, &patch); err != nil || major == 0 && minor < 177 {
		return fmt.Errorf("codex: version %q does not supply the required hooks; install Codex CLI 0.177.0 or later", strings.TrimSpace(string(out)))
	}
	return nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// Start implements harness.Harness. Each run has its own home, hooks and usage
// file, so local user settings cannot supply extra tools or change the guard.
func (h *Harness) Start(ctx context.Context, spec harness.RunSpec) (harness.Session, error) {
	dir, err := os.MkdirTemp("", "istari-codex-")
	if err != nil {
		return nil, fmt.Errorf("codex: create run directory: %w", err)
	}
	cleanup := func() { os.RemoveAll(dir) } //nolint:errcheck // only temporary run files remain if cleanup fails
	home := h.authDir
	if home == "" {
		home = os.Getenv("CODEX_HOME")
	}
	if home == "" {
		home = filepath.Join(os.Getenv("HOME"), ".codex")
	}
	// The login stays in the user's home. Codex may read it through this link.
	auth := filepath.Join(home, "auth.json")
	if _, err := os.Stat(auth); err == nil {
		if err := os.Symlink(auth, filepath.Join(dir, "auth.json")); err != nil {
			cleanup()
			return nil, fmt.Errorf("codex: link login: %w", err)
		}
	} else if !os.IsNotExist(err) {
		cleanup()
		return nil, fmt.Errorf("codex: read login: %w", err)
	}
	usage := filepath.Join(dir, "usage.jsonl")
	hooks := map[string]any{"PostModelRequest": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "{ cat; printf '\n'; } >> " + quote(usage)}}}}}
	if spec.Guard != "" {
		hooks["PreToolUse"] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": spec.Guard + " --harness " + Name, "timeout": 30}}}}
	}
	// The dedicated home supplies only the hooks of this run.
	encoded, err := json.Marshal(hooks)
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte(`{"hooks":`+string(encoded)+`}`), 0600); err != nil {
		cleanup()
		return nil, err
	}
	a := []string{"exec", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--json", "--dangerously-bypass-hook-trust", "--sandbox", "danger-full-access", "-c", `approval_policy="never"`, "-c", `features.hooks=true`, "-c", `features.apps=false`, "-c", `features.remote_plugin=false`, "-c", `features.code_mode=false`, "-c", `features.enable_fanout=false`, "-c", `web_search="disabled"`, "-c", `mcp_servers={}`, "-c", `plugins={}`}
	// The untrusted project layer cannot install tools, hooks or instructions.
	a = append(a, "-c", "projects={"+strconv.Quote(spec.Workdir)+`={trust_level="untrusted"}}`)
	if spec.Model != "" {
		a = append(a, "--model", spec.Model)
	}
	if spec.ReasoningEffort != "" {
		a = append(a, "-c", "model_reasoning_effort="+strconv.Quote(spec.ReasoningEffort))
	}
	if spec.Instructions != "" {
		a = append(a, "-c", "developer_instructions="+strconv.Quote(spec.Instructions))
	}
	a = append(a, "-")
	policy, err := json.Marshal(spec.Permissions)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("codex: encode permissions: %w", err)
	}
	env := environment(spec)
	env = append(env, "CODEX_HOME="+dir, "ISTARI_CODEX_PERMISSIONS="+string(policy), "ISTARI_CODEX_USAGE="+usage)
	return startSession(ctx, h.binary, a, spec, env, usage, cleanup)
}

func environment(spec harness.RunSpec) []string {
	keys := []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "TMPDIR", "TERM", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy", "OPENAI_API_KEY", "OPENAI_BASE_URL"}
	var env []string
	for _, key := range keys {
		if _, own := spec.Env[key]; !own {
			if v, ok := os.LookupEnv(key); ok {
				env = append(env, key+"="+v)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(spec.Env)) {
		env = append(env, key+"="+spec.Env[key])
	}
	// Calls to istari must use the binary that owns the run.
	self, err := os.Executable()
	if err == nil {
		for i, kv := range env {
			if strings.HasPrefix(kv, "PATH=") {
				env[i] = "PATH=" + filepath.Dir(self) + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
			}
		}
	}
	return env
}
