package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		r.code = exit.ExitCode()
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

// screenshotName gives the file name of the --screenshot argument of a call.
func screenshotName(call string) string {
	for _, a := range strings.Fields(call) {
		if path, ok := strings.CutPrefix(a, "--screenshot="); ok {
			return filepath.Base(path)
		}
	}
	return ""
}

func TestMockupsNamesEachPictureByTheHeadingOfItsFrame(t *testing.T) {
	t.Parallel()
	html := realMockups(t)
	// The heading text before each frame, "1 Agents", gives agents.png.
	frames := regexp.MustCompile(`<h2>\d+ (\w+)</h2>\s*<div class="frame"`).FindAllSubmatch(html, -1)
	if got := strings.Count(string(html), `class="frame"`); got != len(frames) {
		t.Fatalf("%d frames, %d of them after a heading", got, len(frames))
	}
	var want []string
	for _, f := range frames {
		want = append(want, strings.ToLower(string(f[1]))+".png")
	}
	r := runMockups(t, html, "")
	var got []string
	for _, call := range r.calls {
		got = append(got, screenshotName(call))
	}
	if !slices.Equal(got, want) {
		t.Errorf("pictures = %q, want %q (from the headings)\n%s", got, want, r.output)
	}
}

func TestMockupsFailsBeforeChromeWhenFramesAndNamesDoNotMatch(t *testing.T) {
	t.Parallel()
	frame := "<h2>n Screen</h2>\n<div class=\"frame\"><div class=\"t\"></div></div>\n"
	page := func(frames int) []byte {
		return []byte("<html><head><style></style>\n</head>\n<body>\n" + strings.Repeat(frame, frames) + "</body></html>\n")
	}
	for _, tc := range []struct {
		name    string
		frames  int
		message string
	}{
		{"a name without a frame", 3, "decisions has no frame"},
		{"a frame without a name", 5, "frame 5 has no name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := runMockups(t, page(tc.frames), "")
			if r.code == 0 {
				t.Errorf("exit 0, want a failure\n%s", r.output)
			}
			if !strings.Contains(r.output, tc.message) {
				t.Errorf("output = %q, want %q", r.output, tc.message)
			}
			if len(r.calls) != 0 {
				t.Errorf("chrome calls = %q, want none", r.calls)
			}
		})
	}
}

func TestMockupsWithoutChromeStopsWithAMessageThatNamesThePaths(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "no-chrome")
	r := runMockups(t, realMockups(t), missing)
	if r.code == 0 {
		t.Errorf("exit 0, want a failure\n%s", r.output)
	}
	for _, path := range []string{
		"CHROME=" + missing,
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
	} {
		if !strings.Contains(r.output, path) {
			t.Errorf("output = %q, want %q", r.output, path)
		}
	}
	if len(r.calls) != 0 {
		t.Errorf("chrome calls = %q, want none", r.calls)
	}
}

func TestMockupsMakesEachPictureWithHeadlessChromeAt1180x740Scale2(t *testing.T) {
	t.Parallel()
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
