package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/config"
)

func TestSpecExampleLoads(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load("testdata/spec-example.toml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Daemon.MaxConcurrentRuns; got != 4 {
		t.Errorf("daemon.max_concurrent_runs = %d, want 4", got)
	}
	if got := cfg.Defaults.Merge.AutoMaxSize; got != "S" {
		t.Errorf("defaults.merge.auto_max_size = %q, want S", got)
	}
	if got := cfg.Defaults.Merge.AutoMaxLines["S"]; got != 200 {
		t.Errorf("defaults.merge.auto_max_lines.S = %d, want 200", got)
	}
	if got := cfg.Defaults.Merge.AutoMaxFiles["L"]; got != 40 {
		t.Errorf("defaults.merge.auto_max_files.L = %d, want 40", got)
	}
	if got := cfg.Defaults.BudgetUSD["M"]; got != 15 {
		t.Errorf("defaults.budget_usd.M = %v, want 15", got)
	}
	if got := cfg.GitHubApp; got.AppID != 123456 || got.PrivateKey != "~/.config/istari/istari-app.pem" {
		t.Errorf("github_app = %+v", got)
	}
	if got := cfg.Slack.OpsChannel; got != "#agents-ops" {
		t.Errorf("slack.ops_channel = %q, want #agents-ops", got)
	}
	if len(cfg.Projects) != 2 {
		t.Fatalf("projects = %d, want 2", len(cfg.Projects))
	}
	billing := cfg.Projects[1]
	if billing.Name != "billing" || len(billing.Repos) != 2 {
		t.Fatalf("second project = %+v, want billing with two repos", billing)
	}
	if !billing.Repos[0].Primary || billing.Repos[1].DoneWhen != "released" {
		t.Errorf("billing repos = %+v, want the first primary and the second done_when=released", billing.Repos)
	}
	if got := cfg.Projects[0].Tickets.Provider; got != "github" {
		t.Errorf("web tickets.provider = %q, want github", got)
	}
	if got := cfg.Projects[0].MaxConcurrentRuns; got == nil || *got != 2 {
		t.Errorf("web max_concurrent_runs = %v, want 2", got)
	}
	if got := cfg.Projects[1].MaxConcurrentRuns; got != nil {
		t.Errorf("billing max_concurrent_runs = %d, want none (no own limit)", *got)
	}
	if got := cfg.Defaults.MaxConcurrentRunsByRole["reviewer"]; got != 2 {
		t.Errorf("defaults.max_concurrent_runs_by_role.reviewer = %d, want 2", got)
	}
	if got, want := cfg.Roles["reviewer"], (config.Role{Harness: "claude-code", Model: "claude-opus-5-5"}); got != want {
		t.Errorf("roles.reviewer = %+v, want %+v", got, want)
	}
	if got, want := cfg.Retention.Workspaces, (config.RetentionRule{Mode: "delete", After: "0m"}); got != want {
		t.Errorf("retention.workspaces = %+v, want %+v", got, want)
	}
}

func TestARoleWithoutKeysLeavesThemToTheAdapter(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(writeConfig(t, "[roles.planner]\nmodel = \"m-1\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.Roles["planner"], (config.Role{Model: "m-1"}); got != want {
		t.Errorf("roles.planner = %+v, want %+v", got, want)
	}
}

func TestWithoutRetentionEachTableHasItsSpecDefault(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(writeConfig(t, "[report]\nat = \"07:00\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	keep := config.RetentionRule{Mode: "keep"}
	for _, tc := range []struct {
		table string
		got   config.RetentionRule
		want  config.RetentionRule
	}{
		{"events", cfg.Retention.Events, keep},
		{"transcripts", cfg.Retention.Transcripts, keep},
		{"daemon_log", cfg.Retention.DaemonLog, keep},
		{"workspaces", cfg.Retention.Workspaces, config.RetentionRule{Mode: "delete", After: "0m"}},
		{"repos", cfg.Retention.Repos, keep},
		{"branches", cfg.Retention.Branches, keep},
	} {
		if tc.got != tc.want {
			t.Errorf("retention.%s = %+v, want %+v", tc.table, tc.got, tc.want)
		}
	}
}

func TestAnUnknownRetentionModeIsRefused(t *testing.T) {
	t.Parallel()
	_, err := config.Load(writeConfig(t, "[retention.events]\nmode = \"archive\"\n"))
	assertErrorNames(t, err, "retention.events.mode")
}

func TestARetentionAfterLoadsInDaysHoursOrMinutes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		after string
		want  time.Duration
	}{
		{"30d", 720 * time.Hour},
		{"12h", 12 * time.Hour},
		{"90m", 90 * time.Minute},
	} {
		cfg, err := config.Load(writeConfig(t, "[retention.events]\nmode = \"delete\"\nafter = \""+tc.after+"\"\n"))
		if err != nil {
			t.Fatalf("after %q: Load: %v", tc.after, err)
		}
		if got := cfg.Retention.Events.Age(); got != tc.want {
			t.Errorf("after %q: Age = %v, want %v", tc.after, got, tc.want)
		}
	}
}

func TestAPresentRetentionTableReplacesItsDefault(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		"[retention.workspaces]\nmode = \"keep\"\n",
		"[retention.workspaces]\n",
	} {
		cfg, err := config.Load(writeConfig(t, body))
		if err != nil {
			t.Fatalf("%q: Load: %v", body, err)
		}
		if got, want := cfg.Retention.Workspaces, (config.RetentionRule{Mode: "keep"}); got != want {
			t.Errorf("%q: retention.workspaces = %+v, want %+v", body, got, want)
		}
	}
}

func TestABadRetentionTableIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ body, key string }{
		{"[retention.events]\nmode = \"delete\"\n", "retention.events.after"},
		{"[retention.repos]\nmode = \"keep\"\nafter = \"30d\"\n", "retention.repos.after"},
		{"[retention.branches]\nmode = \"delete\"\nafter = \"3w\"\n", "retention.branches.after"},
		{"[retention.branches]\nmode = \"delete\"\nafter = \"-1d\"\n", "retention.branches.after"},
		{"[retention.photos]\nmode = \"keep\"\n", "retention.photos"},
	} {
		_, err := config.Load(writeConfig(t, tc.body))
		assertErrorNames(t, err, tc.key)
	}
}

// writeConfig writes body to a temporary config file and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertErrorNames(t *testing.T, err error, key string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Load succeeded, want an error naming %q", key)
	}
	if !strings.Contains(err.Error(), key) {
		t.Fatalf("error %q does not name %q", err, key)
	}
}

func TestUnknownKeyIsNamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ body, key string }{
		{"[daemon]\nmax_concurent_runs = 4\n", "daemon.max_concurent_runs"},
		{"[[project]]\nname = \"web\"\nbranch = \"main\"\n", "project.branch"},
		{"[roles.planner]\nmodle = \"m-1\"\n", "roles.planner.modle"},
	} {
		_, err := config.Load(writeConfig(t, tc.body))
		assertErrorNames(t, err, tc.key)
	}
}

func TestWrongTypeIsNamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ body, key string }{
		{"[daemon]\nmax_concurrent_runs = \"four\"\n", "daemon.max_concurrent_runs"},
		{"[defaults]\nplan_gate = \"no\"\n", "defaults.plan_gate"},
		{"[[project]]\nname = \"web\"\nmax_concurrent_runs = 1.5\n", "max_concurrent_runs"},
		{"[defaults.max_concurrent_runs_by_role]\nreviewer = \"two\"\n", "max_concurrent_runs_by_role"},
	} {
		_, err := config.Load(writeConfig(t, tc.body))
		assertErrorNames(t, err, tc.key)
	}
}

func TestInvalidValueIsNamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ body, key string }{
		{"[daemon]\nmax_concurrent_runs = 0\n", "daemon.max_concurrent_runs"},
		{"[defaults]\npriority = \"P9\"\n", "defaults.priority"},
		{"[defaults]\nzones = \"sometimes\"\n", "defaults.zones"},
		{"[defaults.merge]\nmode = \"yolo\"\n", "defaults.merge.mode"},
		{"[defaults.merge]\nauto_max_size = \"XXL\"\n", "defaults.merge.auto_max_size"},
		{"[defaults.merge]\nmethod = \"octopus\"\n", "defaults.merge.method"},
		{"[defaults.budget_usd]\nHUGE = 100\n", "defaults.budget_usd.HUGE"},
		{"[defaults.merge.auto_max_lines]\nXL = 100\n", "defaults.merge.auto_max_lines.XL"},
		{"[defaults.merge.auto_max_lines]\nS = 0\n", "defaults.merge.auto_max_lines.S"},
		{"[defaults.merge.auto_max_files]\nHUGE = 5\n", "defaults.merge.auto_max_files.HUGE"},
		{"[defaults.merge.auto_max_files]\nM = -1\n", "defaults.merge.auto_max_files.M"},
		{"[[project]]\nrepo = \"acme/web\"\n", "project[0].name"},
		{"[[project]]\nname = \"web\"\nmax_concurrent_runs = 0\n", "project[0].max_concurrent_runs"},
		{"[[project]]\nname = \"web\"\nmax_concurrent_runs = -1\n", "project[0].max_concurrent_runs"},
		{"[defaults.max_concurrent_runs_by_role]\nreviewer = 0\n", "defaults.max_concurrent_runs_by_role.reviewer"},
	} {
		_, err := config.Load(writeConfig(t, tc.body))
		assertErrorNames(t, err, tc.key)
	}
}

func TestAProjectWithoutAdmissionIsTrustedAndLabelLoadsAsLabel(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(writeConfig(t, "[[project]]\nname = \"web\"\nadmission = \"label\"\n\n[[project]]\nname = \"api\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Projects[0].Admission; got != config.AdmissionLabel {
		t.Errorf("web admission = %q, want label", got)
	}
	if got := cfg.Projects[1].Admission.OrDefault(); got != config.AdmissionTrusted {
		t.Errorf("api admission = %q, want trusted (the default)", got)
	}
}

func TestUnknownAdmissionNamesFileAndLine(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, "[[project]]\nname = \"web\"\nadmission = \"bogus\"\n")
	_, err := config.Load(path)
	assertErrorNames(t, err, path)
	assertErrorNames(t, err, "line 3")
	assertErrorNames(t, err, "bogus")
}

func TestDeliverySettingsAreRefusedOutsideRepositoryConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body string }{
		{"installation", "[delivery]\nmode = 'direct'\ntarget_branch = 'dev'\n"},
		{"project", "[[project]]\nname = 'web'\n[project.delivery]\nmode = 'direct'\ntarget_branch = 'dev'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := config.Load(writeConfig(t, tc.body))
			assertErrorNames(t, err, "delivery")
		})
	}
}

func TestOmittedKeysTakeTheSpecDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(writeConfig(t, "[defaults.budget_usd]\nM = 20\n\n[defaults.merge.auto_max_lines]\nM = 600\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	checks := []struct {
		key       string
		got, want any
	}{
		{"daemon.data_dir", cfg.Daemon.DataDir, "~/.local/share/istari"},
		{"daemon.max_concurrent_runs", cfg.Daemon.MaxConcurrentRuns, 4},
		{"defaults.max_review_rounds", cfg.Defaults.MaxReviewRounds, 3},
		{"defaults.max_attempts", cfg.Defaults.MaxAttempts, 3},
		{"defaults.plan_gate", cfg.Defaults.PlanGate, false},
		{"defaults.priority", cfg.Defaults.Priority, "P2"},
		{"defaults.zones", cfg.Defaults.Zones, "serialize"},
		{"defaults.merge.mode", cfg.Defaults.Merge.Mode, "after_approval"},
		{"defaults.merge.auto_max_size", cfg.Defaults.Merge.AutoMaxSize, "S"},
		{"defaults.merge.method", cfg.Defaults.Merge.Method, "squash"},
		{"defaults.budget_usd.XS", cfg.Defaults.BudgetUSD["XS"], 2.0},
		{"defaults.budget_usd.S", cfg.Defaults.BudgetUSD["S"], 5.0},
		{"defaults.budget_usd.M", cfg.Defaults.BudgetUSD["M"], 20.0},
		{"defaults.budget_usd.L", cfg.Defaults.BudgetUSD["L"], 30.0},
		{"defaults.merge.auto_max_lines.XS", cfg.Defaults.Merge.AutoMaxLines["XS"], 50},
		{"defaults.merge.auto_max_lines.S", cfg.Defaults.Merge.AutoMaxLines["S"], 200},
		{"defaults.merge.auto_max_lines.M", cfg.Defaults.Merge.AutoMaxLines["M"], 600},
		{"defaults.merge.auto_max_lines.L", cfg.Defaults.Merge.AutoMaxLines["L"], 1000},
		{"defaults.merge.auto_max_files.XS", cfg.Defaults.Merge.AutoMaxFiles["XS"], 3},
		{"defaults.merge.auto_max_files.S", cfg.Defaults.Merge.AutoMaxFiles["S"], 10},
		{"defaults.merge.auto_max_files.M", cfg.Defaults.Merge.AutoMaxFiles["M"], 20},
		{"defaults.merge.auto_max_files.L", cfg.Defaults.Merge.AutoMaxFiles["L"], 40},
		{"tui.theme", cfg.TUI.Theme, "terminal"},
		{"report.at", cfg.Report.At, "08:00"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.key, c.got, c.want)
		}
	}
}

func TestTheStopCheckpointTimeoutIsADuration(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(writeConfig(t, "[daemon]\nstop_checkpoint_timeout = \"20m\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Daemon.StopCheckpoint(); got != 20*time.Minute {
		t.Errorf("daemon.stop_checkpoint_timeout = %s, want 20m", got)
	}
	cfg, err = config.Load(writeConfig(t, "[daemon]\nmax_concurrent_runs = 2\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Daemon.StopCheckpoint(); got != 0 {
		t.Errorf("an absent daemon.stop_checkpoint_timeout = %s, want 0 (the runner's default)", got)
	}
	for _, bad := range []string{"soon", "0s", "-5m"} {
		_, err := config.Load(writeConfig(t, "[daemon]\nstop_checkpoint_timeout = \""+bad+"\"\n"))
		assertErrorNames(t, err, "daemon.stop_checkpoint_timeout")
	}
}

func TestTheRunLimitsAndTheDailyBudgetLoadAndDefaultToNoLimit(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(writeConfig(t, "[daemon]\ndaily_budget_usd = 50\n\n[defaults]\nmax_run_tokens = 2000000\nmax_run_cost_usd = 4.5\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Daemon.DailyBudgetUSD; got != 50 {
		t.Errorf("daemon.daily_budget_usd = %v, want 50", got)
	}
	if got := cfg.Defaults.MaxRunTokens; got != 2000000 {
		t.Errorf("defaults.max_run_tokens = %d, want 2000000", got)
	}
	if got := cfg.Defaults.MaxRunCostUSD; got != 4.5 {
		t.Errorf("defaults.max_run_cost_usd = %v, want 4.5", got)
	}

	cfg, err = config.Load(writeConfig(t, "[daemon]\nmax_concurrent_runs = 2\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Daemon.DailyBudgetUSD != 0 || cfg.Defaults.MaxRunTokens != 0 || cfg.Defaults.MaxRunCostUSD != 0 {
		t.Errorf("absent keys = %v, %d, %v; want 0 (no limit) for each", cfg.Daemon.DailyBudgetUSD, cfg.Defaults.MaxRunTokens, cfg.Defaults.MaxRunCostUSD)
	}

	for _, tc := range []struct{ body, key string }{
		{"[daemon]\ndaily_budget_usd = -1\n", "daemon.daily_budget_usd"},
		{"[defaults]\nmax_run_tokens = -1\n", "defaults.max_run_tokens"},
		{"[defaults]\nmax_run_cost_usd = -0.5\n", "defaults.max_run_cost_usd"},
	} {
		_, err := config.Load(writeConfig(t, tc.body))
		assertErrorNames(t, err, tc.key)
	}
}

func TestDataDirExpandsTheHomeDirectory(t *testing.T) {
	// Serial: sets HOME with t.Setenv.
	t.Setenv("HOME", "/home/alex")
	for in, want := range map[string]string{
		"~/.local/share/istari": "/home/alex/.local/share/istari",
		"/var/lib/istari":       "/var/lib/istari",
		"~":                     "/home/alex",
	} {
		got, err := config.Daemon{DataDir: in}.DataDirPath()
		if err != nil || got != want {
			t.Errorf("DataDirPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestARoleLoadsItsReasoningEffort(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[roles.planner]\nharness = \"codex\"\nmodel = \"gpt-6.1-sol\"\nreasoning_effort = \"medium\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Roles["planner"].ReasoningEffort; got != "medium" {
		t.Errorf("reasoning_effort=%q, want medium", got)
	}
}
