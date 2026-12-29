package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/sbraznikov/istari/internal/pipeline"
)

// localCheckIdentity is conservative: only explicit, read-only Go test commands
// can reuse. Unknown commands, ignored inputs and local replacements miss.
// Required race and flaky repetitions always run (spec sections 7.7 and 12).
func localCheckIdentity(ctx context.Context, dir string, check pipeline.Check, command string, checks pipeline.Checks, tests []string, base string) string {
	if !check.Reuse || check.Exclusive || check.Name == "race" || check.Name == "flaky" || base == "" {
		return ""
	}
	if !strings.HasPrefix(command, "go test ") || strings.ContainsAny(command, "\n;$`|&<>'\"\\") || strings.Contains(command, "-race") || strings.Contains(command, "-count") {
		return ""
	}
	for _, arg := range strings.Fields(command)[2:] {
		if arg == "-short" {
			continue
		}
		if (arg != "." && !strings.HasPrefix(arg, "./")) || strings.ContainsAny(arg, "*?[]") || slices.Contains(strings.Split(arg, "/"), "..") {
			return ""
		}
	}
	ignored, err := gitOut(ctx, dir, "ls-files", "--others", "--ignored", "--exclude-standard")
	if err != nil || ignored != "" {
		return ""
	}
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return ""
	}
	if strings.Contains(string(mod), "replace") || strings.Contains(string(mod), "require") {
		return ""
	}
	if _, err := os.Stat(filepath.Join(dir, "go.work")); !os.IsNotExist(err) {
		return ""
	}
	source, err := captureRecoveryContent(ctx, dir)
	if err != nil {
		return ""
	}
	files, err := gitOut(ctx, dir, "ls-tree", "-r", source)
	if err != nil {
		return ""
	}
	for _, file := range strings.Split(files, "\n") {
		if file != "" && !strings.HasPrefix(file, "100644 ") && !strings.HasPrefix(file, "100755 ") {
			return ""
		}
	}
	tool, err := exec.LookPath("go")
	if err != nil {
		return ""
	}
	binary, err := os.ReadFile(tool)
	if err != nil {
		return ""
	}
	toolHash := sha256.Sum256(binary)
	cmd := exec.CommandContext(ctx, tool, "env", "-json")
	cmd.Dir, cmd.Env = dir, checkEnv()
	toolchain, err := cmd.Output()
	if err != nil {
		return ""
	}
	var values map[string]string
	if err := json.Unmarshal(toolchain, &values); err != nil {
		return ""
	}
	if values["GOFLAGS"] != "" || (values["GOWORK"] != "" && values["GOWORK"] != "off") || values["CGO_ENABLED"] != "0" || values["GO111MODULE"] == "off" || os.Getenv("GOFLAGS") != "" {
		return ""
	}
	env := checkEnv()
	slices.Sort(env)
	data, err := json.Marshal([]any{"scheduler-v1", source, base, tests, command, check, checks, env, runtime.GOOS, runtime.GOARCH, toolHash, string(toolchain)})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// executeOrReuse returns the local identity and original run for the event.
// The caller alone owns the disposable cache; it never feeds CI gates.
func (w *Workspaces) executeOrReuse(ctx context.Context, run Run, moment, name, command, key, provenance string, limit time.Duration) scheduledResult {
	if key == "" || provenance == "" || ctx.Err() != nil {
		return w.executeCheck(ctx, run, moment, name, command, limit)
	}
	return scheduledResult{name: name, status: "green", cached: key + " from " + provenance}
}
