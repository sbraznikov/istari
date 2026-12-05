package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeChrome is a sh script that stands in for Chrome: it writes the file of
// its --screenshot=<path> argument and logs its arguments, one call a line.
const fakeChrome = `#!/bin/sh
for a in "$@"; do
	case $a in
	--screenshot=*) : > "${a#--screenshot=}" ;;
	esac
done
echo "$*" >> "$CHROME_LOG"
`

// mockupsRun is one run of scripts/mockups.sh on a temp dir with a fake
// Chrome.
type mockupsRun struct {
	dir    string
	output string
	code   int
	calls  []string
}

// runMockups copies html to mockups.html of a temp dir and runs mockups.sh
// on that dir with CHROME set to chrome; an empty chrome means the fake.
func runMockups(t *testing.T, html []byte, chrome string) mockupsRun {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mockups.html"), html, 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	if chrome == "" {
		chrome = filepath.Join(bin, "chrome")
		if err := os.WriteFile(chrome, []byte(fakeChrome), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := filepath.Abs("mockups.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, dir)
	cmd.Env = append(os.Environ(), "CHROME="+chrome, "CHROME_LOG="+log)
	out, err := cmd.CombinedOutput()
	r := mockupsRun{dir: dir, output: string(out)}
	if exitErr, ok := err.(*exec.ExitError); ok {
		r.code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(log); err == nil {
		r.calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return r
}

func realMockups(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "docs", "tui", "mockups.html"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMockupsMakesEachPictureWithHeadlessChromeAt1180x740Scale2(t *testing.T) {
	r := runMockups(t, realMockups(t), "")
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.output)
	}
	want := []string{"agents.png", "tickets.png", "events.png", "decisions.png"}
	if len(r.calls) != len(want) {
		t.Fatalf("chrome calls = %q, want %d", r.calls, len(want))
	}
	for i, name := range want {
		call := r.calls[i]
		for _, flag := range []string{"--headless", "--window-size=1180,740", "--force-device-scale-factor=2", "--screenshot=" + filepath.Join(r.dir, name)} {
			if !strings.Contains(call, flag) {
				t.Errorf("call %d = %q, want %s", i+1, call, flag)
			}
		}
		if _, err := os.Stat(filepath.Join(r.dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
