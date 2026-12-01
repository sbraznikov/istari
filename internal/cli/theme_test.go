package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/cli"
)

// themeInstall makes a config file with body and custom themes next to it,
// in themes/<name>.toml as in ~/.config/istari (spec section 10.6), and
// returns the config's path.
func themeInstall(t *testing.T, body string, themes map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "themes"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range themes {
		if err := os.WriteFile(filepath.Join(dir, "themes", name+".toml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut strings.Builder
	code = cli.Execute(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func fields(text string) [][]string {
	var out [][]string
	for line := range strings.SplitSeq(strings.TrimSpace(text), "\n") {
		out = append(out, strings.Fields(line))
	}
	return out
}

func TestThemeCheckWarnsWhenTextContrastIsBelowFourAndAHalf(t *testing.T) {
	t.Parallel()
	cfg := themeInstall(t, "", map[string]string{
		// #777777 on white is 4.48:1 (WCAG).
		"pale": "extends = \"istari-light\"\nbg = \"#ffffff\"\ntext = \"#777777\"\n",
	})
	code, stdout, stderr := run(t, "theme", "check", filepath.Join(filepath.Dir(cfg), "themes", "pale.toml"))
	if code != cli.ExitOK {
		t.Fatalf("istari theme check: exit code %d, want 0 for a warning; stderr:\n%s", code, stderr)
	}
	if want := "warning: text on bg: contrast 4.48:1 is below 4.5:1\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
}

func TestThemeCheckOfAGoodThemeSaysOK(t *testing.T) {
	t.Parallel()
	cfg := themeInstall(t, "", map[string]string{"mine": "extends = \"istari-dark\"\naccent = \"#ff00ff\"\n"})
	code, stdout, _ := run(t, "theme", "check", filepath.Join(filepath.Dir(cfg), "themes", "mine.toml"))
	if code != cli.ExitOK || stdout != "theme mine: ok\n" {
		t.Errorf("istari theme check = %d, %q; want 0, \"theme mine: ok\"", code, stdout)
	}
}

func TestThemeCheckOfABadThemeFails(t *testing.T) {
	t.Parallel()
	cfg := themeInstall(t, "", map[string]string{"bad": "extends = \"istari-dark\"\nbackground = \"#000000\"\n"})
	code, _, stderr := run(t, "theme", "check", filepath.Join(filepath.Dir(cfg), "themes", "bad.toml"))
	if code != cli.ExitFailure || !strings.Contains(stderr, "background is not a color role") {
		t.Errorf("istari theme check = %d, stderr %q; want 1 and the unknown role", code, stderr)
	}
}

func TestThemeListShowsTheBuiltinAndTheCustomThemes(t *testing.T) {
	t.Parallel()
	cfg := themeInstall(t, "", map[string]string{
		"mine":   "extends = \"istari-dark\"\naccent = \"#ff00ff\"\n",
		"broken": "extends = \"solarized\"\n",
	})
	code, stdout, stderr := run(t, "theme", "list", "--config", cfg)
	if code != cli.ExitOK {
		t.Fatalf("istari theme list: exit code %d; stderr:\n%s", code, stderr)
	}
	want := [][]string{
		{"THEME", "KIND", "STATE"},
		{"terminal", "built-in", "ok"},
		{"istari-dark", "built-in", "ok"},
		{"istari-light", "built-in", "ok"},
		{"broken", "custom", "invalid"},
		{"mine", "custom", "ok"},
	}
	got := fields(stdout)
	if len(got) != len(want) {
		t.Fatalf("istari theme list =\n%s\nwant %d lines", stdout, len(want))
	}
	for i := range want {
		if strings.Join(got[i], " ") != strings.Join(want[i], " ") {
			t.Errorf("line %d = %v, want %v", i, got[i], want[i])
		}
	}
}
