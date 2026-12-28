package cli_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
)

// themeInstall makes a config file with body and custom themes next to it,
// in themes/<name>.toml as in ~/.config/istari (spec section 10.5), and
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

func TestThemeCheckAcceptsTheDefaultColorForTheBackground(t *testing.T) {
	t.Parallel()
	cfg := themeInstall(t, "", map[string]string{"plain": "extends = \"istari-dark\"\nbg = \"default\"\n"})
	code, stdout, stderr := run(t, "theme", "check", filepath.Join(filepath.Dir(cfg), "themes", "plain.toml"))
	if code != cli.ExitOK || stdout != "theme plain: ok\n" {
		t.Errorf("istari theme check = %d, %q, stderr %q; want 0, \"theme plain: ok\"", code, stdout, stderr)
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

const billingConfig = `[[project]]
name = "billing"

[[project.repos]]
repo = "acme/service"
primary = true

[[project.repos]]
repo = "acme/core"
`

// serveDaemon serves the istari API on a socket of its own, with the
// project billing: two tickets, one of them on hold. ISTARI_SOCKET points
// the CLI at it.
func serveDaemon(t *testing.T) {
	t.Helper()
	serveDaemonWith(t, api.ServerOptions{})
}

// serveDaemonWith is serveDaemon with the server options opts and the
// records of runs.
func serveDaemonWith(t *testing.T, opts api.ServerOptions, runs ...runner.Run) {
	t.Helper()
	serveDaemonSeeded(t, opts, func(ctx context.Context, k *core.Tickets) {
		for _, ref := range []string{"gh:acme/service#1", "gh:acme/service#2"} {
			if _, err := k.Create(ctx, "human:alex", ref, "billing"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := k.SetHold(ctx, "system", "gh:acme/service#2", "needs_input"); err != nil {
			t.Fatal(err)
		}
	}, runs...)
}

// serveDaemonSeeded serves the istari API on a socket of its own, with the
// server options opts, the tickets that seed makes and the records of runs.
// ISTARI_SOCKET points the CLI at it.
func serveDaemonSeeded(t *testing.T, opts api.ServerOptions, seed func(context.Context, *core.Tickets), runs ...runner.Run) {
	t.Helper()
	ctx := context.Background()
	s := serveStore(t, opts)
	seed(ctx, core.NewTickets(s, core.TicketOptions{}))
	for _, run := range runs {
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Append(ctx, store.Event{Type: "run.started", At: run.Started, Actor: "system"},
			store.Change{Kind: "run", ID: run.ID, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
}

// serveStore serves the istari API with the server options opts over a new
// store on a socket of its own and returns the store. ISTARI_SOCKET points
// the CLI at it.
func serveStore(t *testing.T, opts api.ServerOptions) store.Store {
	t.Helper()
	// A short directory: a socket path has a limit of about 100 bytes.
	dir, err := os.MkdirTemp("", "itop")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s, err := store.Open(filepath.Join(dir, "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	srv := api.NewServer(s, opts)
	t.Cleanup(srv.Close)
	socket := filepath.Join(dir, api.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv}
	var wg sync.WaitGroup
	wg.Go(func() { _ = hs.Serve(l) })
	t.Cleanup(func() { _ = hs.Close(); wg.Wait() })
	t.Setenv("ISTARI_SOCKET", socket)
	t.Setenv("ISTARI_TOKEN", "")
	return s
}

// top runs istari top without a terminal, which prints one frame.
func top(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := run(t, append([]string{"top"}, args...)...)
	if code != cli.ExitOK {
		t.Fatalf("istari top: exit code %d; stderr:\n%s", code, stderr)
	}
	return stdout
}

var sgrRe = regexp.MustCompile("\x1b\\[[0-9;]*m")

func TestTopShowsTheProjectWithItsCountersInTheHeader(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	serveDaemon(t)
	t.Setenv("NO_COLOR", "1")
	cfg := themeInstall(t, billingConfig, nil)
	header := strings.Split(sgrRe.ReplaceAllString(top(t, "--config", cfg), ""), "\n")[0]
	for _, want := range []string{" istari  billing service · core ", "Board · Needs you 1", "0/4 slots · 1 blocked · 0 done today  $0"} {
		if !strings.Contains(header, want) {
			t.Errorf("header = %q, want %q in it", header, want)
		}
	}
}

func TestTheDecisionsNumberCountsOnlyTheItemsThatWaitForAHuman(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	ctx := context.Background()
	s := serveStore(t, api.ServerOptions{})
	k := core.NewTickets(s, core.TicketOptions{})
	tickets := []struct {
		ref   string
		state core.TicketState
		hold  string
	}{
		{"gh:acme/service#1", core.TicketReady, "waiting_dependency"},
		{"gh:acme/service#2", core.TicketInProgress, "needs_input"},
		{"gh:acme/service#3", core.TicketAwaitingApproval, ""},
	}
	for _, tk := range tickets {
		if _, err := k.Recover(ctx, "system", core.NewTicket{Ref: tk.ref, Project: "billing"}, tk.state, tk.hold); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := core.NewTasks(s, core.TaskOptions{}).Create(ctx, "system",
		core.NewTask{ID: "s_0303030303_r1_approve", Ticket: "gh:acme/service#3", Project: "billing", Role: "github_review"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NO_COLOR", "1")
	cfg := themeInstall(t, billingConfig, nil)
	header := strings.Split(sgrRe.ReplaceAllString(top(t, "--config", cfg), ""), "\n")[0]
	for _, want := range []string{"Board · Needs you 2", "2 blocked"} {
		if !strings.Contains(header, want) {
			t.Errorf("header = %q, want %q in it", header, want)
		}
	}
}

func TestAHoldThatTheSystemLiftsIsOnHoldButNotADecision(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	serveDaemonSeeded(t, api.ServerOptions{}, func(ctx context.Context, k *core.Tickets) {
		holds := map[string]string{
			"gh:acme/service#1": "waiting_dependency",
			"gh:acme/service#2": "waiting_zone",
			"gh:acme/service#3": "paused",
		}
		for ref, hold := range holds {
			if _, err := k.Recover(ctx, "system", core.NewTicket{Ref: ref, Project: "billing"}, core.TicketReady, hold); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Setenv("NO_COLOR", "1")
	cfg := themeInstall(t, billingConfig, nil)
	header := strings.Split(sgrRe.ReplaceAllString(top(t, "--config", cfg), ""), "\n")[0]
	for _, want := range []string{"Board · Needs you 0", "2 blocked"} {
		if !strings.Contains(header, want) {
			t.Errorf("header = %q, want %q in it", header, want)
		}
	}
}

func TestWithNOCOLORTopPrintsNoColorSequences(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET, NO_COLOR and COLORTERM.
	serveDaemon(t)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("COLORTERM", "truecolor")
	frame := top(t, "--config", themeInstall(t, billingConfig, nil), "--theme", "istari-dark")
	// A color is an SGR parameter 30-38, 40-48, 90-97 or 100-107; bold (1),
	// dimming (2), underline (4) and reverse (7) may stay.
	for _, sgr := range sgrRe.FindAllString(frame, -1) {
		for p := range strings.SplitSeq(strings.TrimSuffix(strings.TrimPrefix(sgr, "\x1b["), "m"), ";") {
			if n, err := strconv.Atoi(p); err == nil && (n >= 30 && n <= 48 || n >= 90 && n <= 107) {
				t.Fatalf("the frame has the color sequence %q:\n%q", sgr, frame)
			}
		}
	}
}

// Screen backgrounds: istari-dark bg #14161b, istari-light bg #f6f7f9.
const (
	darkBg  = "48;2;20;22;27m"
	lightBg = "48;2;246;247;249m"
)

func TestTheThemeFlagWinsOverTheConfig(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET, NO_COLOR and COLORTERM.
	serveDaemon(t)
	t.Setenv("NO_COLOR", "")
	t.Setenv("COLORTERM", "truecolor")
	cfg := themeInstall(t, billingConfig+"\n[tui]\ntheme = \"istari-light\"\n", nil)
	if frame := top(t, "--config", cfg, "--theme", "istari-dark"); !strings.Contains(frame, darkBg) || strings.Contains(frame, lightBg) {
		t.Errorf("with --theme istari-dark the frame has not the istari-dark background:\n%q", frame)
	}
	if frame := top(t, "--config", cfg); !strings.Contains(frame, lightBg) {
		t.Errorf("without --theme the frame has not the istari-light background of the config:\n%q", frame)
	}
}

func TestTopWithAThemeThatDoesNotExistFails(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET.
	serveDaemon(t)
	code, _, stderr := run(t, "top", "--config", themeInstall(t, billingConfig, nil), "--theme", "solarized")
	if code != cli.ExitFailure || !strings.Contains(stderr, "solarized") {
		t.Errorf("istari top --theme solarized = %d, stderr %q; want 1 and the theme name", code, stderr)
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
