package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/harness/harnesstest"
)

// hooklessCount makes each fake's name unique when -count runs a test again.
var hooklessCount atomic.Int64

func TestDoctorFailsTheRowOfAHarnessThatCannotRunTheGitGuard(t *testing.T) {
	t.Parallel()
	name := harnesstest.RegisterHookless("hookless-doctor-" + strconv.FormatInt(hooklessCount.Add(1), 10)).Name()
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	code := cli.Execute([]string{"doctor", "--config", cfg}, &stdout, &stderr)
	if code == cli.ExitOK {
		t.Fatalf("istari doctor: exit code = %d, want a failure; stdout:\n%s", code, stdout.String())
	}
	var row string
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if strings.Contains(line, "harness "+name+" ") {
			row = line
		}
	}
	if !strings.Contains(row, "FAIL") || !strings.Contains(row, "git guard") || !strings.Contains(row, "set [roles.<role>] harness in the installation config") {
		t.Fatalf("row = %q, want FAIL with the git guard as the reason and the next step; stdout:\n%s", row, stdout.String())
	}
}

// writeSized writes a file of n bytes at path, with its parent directories.
func writeSized(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

// retentionDoctor runs istari doctor with data_dir and HOME in temp dirs; fill
// writes the data before the run.
func retentionDoctor(t *testing.T, retention string, fill func(dataDir, home string), args ...string) (int, string) {
	t.Helper()
	dataDir, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	fill(dataDir, home)
	cfg := filepath.Join(t.TempDir(), "config.toml")
	body := "[daemon]\ndata_dir = " + strconv.Quote(dataDir) + "\n\n[retention]\n" + retention
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	code := cli.Execute(append([]string{"doctor", "--config", cfg}, args...), &stdout, &stderr)
	return code, stdout.String()
}

func TestDoctorListsTheRetentionOfEachKindOfDataWithItsSize(t *testing.T) {
	// Not parallel: sets the process environment's HOME.
	code, out := retentionDoctor(t, `events = { mode = "delete", after = "30d" }`+"\n", func(dataDir, home string) {
		writeSized(t, filepath.Join(dataDir, "istari.db"), 100)
		writeSized(t, filepath.Join(dataDir, "istari.db-wal"), 20)
		writeSized(t, filepath.Join(dataDir, "runs", "r_1.jsonl"), 300)
		writeSized(t, filepath.Join(dataDir, "runs", "r_1", "result.yaml"), 7)
		writeSized(t, filepath.Join(dataDir, "workspaces", "web", "web", "12", "main.go"), 1000)
		writeSized(t, filepath.Join(dataDir, "repos", "acme", "web.git", "HEAD"), 23)
		writeSized(t, filepath.Join(home, "Library", "Logs", "istari.log"), 50)
		writeSized(t, filepath.Join(home, "Library", "Logs", "istari.log.1"), 25)
	}, "--json")
	var checks []struct {
		Name   string `json:"name"`
		OK     bool   `json:"ok"`
		Warn   bool   `json:"warn"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal([]byte(out), &checks); err != nil {
		t.Fatalf("istari doctor --json (exit %d): %v; stdout:\n%s", code, err, out)
	}
	var got []string
	for _, c := range checks {
		if strings.HasPrefix(c.Name, "retention ") {
			if !c.OK || c.Warn {
				t.Errorf("row %q: ok = %v, warn = %v, want ok", c.Name, c.OK, c.Warn)
			}
			got = append(got, c.Name+": "+c.Detail)
		}
	}
	want := []string{
		"retention events: delete after 30d, 120 B",
		"retention transcripts: keep, 307 B",
		"retention daemon_log: keep, 75 B",
		"retention workspaces: delete after 0m, 1000 B",
		"retention repos: keep, 23 B",
		"retention branches: keep, remote",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("retention rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestDoctorWarnsAndDoesNotFailWhenARetentionSizeCannotBeRead(t *testing.T) {
	// Not parallel: sets the process environment's HOME.
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory without permissions")
	}
	code, out := retentionDoctor(t, "", func(dataDir, _ string) {
		locked := filepath.Join(dataDir, "runs", "r_1")
		writeSized(t, filepath.Join(locked, "result.yaml"), 7)
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	})
	row := tableRow(out, "retention transcripts")
	if !strings.Contains(row, " warn ") || !strings.Contains(row, "permission denied") {
		t.Fatalf("row = %q, want warn with the read error; stdout:\n%s", row, out)
	}
	if !strings.Contains(out, " FAIL ") && code != cli.ExitOK {
		t.Fatalf("istari doctor: exit code = %d with no FAIL row, want %d; stdout:\n%s", code, cli.ExitOK, out)
	}
}

// tableRow returns the line of out whose first column is name.
func tableRow(out, name string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, name+" ") {
			return line
		}
	}
	return ""
}

func TestDoctorTableShowsEachRetentionSizeInAReadableUnit(t *testing.T) {
	// Not parallel: sets the process environment's HOME.
	_, out := retentionDoctor(t, "", func(dataDir, _ string) {
		writeSized(t, filepath.Join(dataDir, "istari.db"), 1536)
		writeSized(t, filepath.Join(dataDir, "runs", "r_1.jsonl"), 3*1024*1024)
		writeSized(t, filepath.Join(dataDir, "workspaces", "a"), 512)
	})
	for name, want := range map[string]string{
		"retention events":      "keep, 1.5 KiB",
		"retention transcripts": "keep, 3.0 MiB",
		"retention workspaces":  "delete after 0m, 512 B",
		"retention repos":       "keep, 0 B",
		"retention branches":    "keep, remote",
	} {
		row := tableRow(out, name)
		if !strings.Contains(row, " ok ") || !strings.HasSuffix(strings.TrimSpace(row), want) {
			t.Errorf("row %q = %q, want ok and %q; stdout:\n%s", name, row, want, out)
		}
	}
}
