// Package config loads the installation config, ~/.config/istari/config.toml
// (spec section 12).
package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the installation config.
type Config struct {
	Daemon   Daemon   `toml:"daemon"`
	Defaults Defaults `toml:"defaults"`
	// Roles sets, by role, how the role runs (spec sections 7.2 and 12); a
	// role or key that is absent comes from the harness adapter's default.
	Roles     map[string]Role `toml:"roles"`
	GitHubApp GitHubApp       `toml:"github_app"`
	Slack     Slack           `toml:"slack"`
	TUI       TUI             `toml:"tui"`
	Report    Report          `toml:"report"`
	Retention Retention       `toml:"retention"`
	Projects  []Project       `toml:"project"`
}

// Retention sets, per kind of data, how long istari keeps it (spec sections
// 8 and 12). The retention pass of the daemon reads it.
type Retention struct {
	Events      RetentionRule `toml:"events"`
	Transcripts RetentionRule `toml:"transcripts"`
	DaemonLog   RetentionRule `toml:"daemon_log"`
	Workspaces  RetentionRule `toml:"workspaces"`
	Repos       RetentionRule `toml:"repos"`
	Branches    RetentionRule `toml:"branches"`
}

// RetentionTable is one table of [retention] with its name.
type RetentionTable struct {
	Name string
	Rule RetentionRule
}

// Tables returns the six tables in the order of spec section 12.
func (r Retention) Tables() []RetentionTable {
	rules := r.rules()
	tables := make([]RetentionTable, len(rules))
	for i, rule := range rules {
		tables[i] = RetentionTable{Name: rule.name, Rule: *rule.rule}
	}
	return tables
}

// rules gives each table's name and a pointer to its rule.
func (r *Retention) rules() []struct {
	name string
	rule *RetentionRule
} {
	return []struct {
		name string
		rule *RetentionRule
	}{
		{"events", &r.Events},
		{"transcripts", &r.Transcripts},
		{"daemon_log", &r.DaemonLog},
		{"workspaces", &r.Workspaces},
		{"repos", &r.Repos},
		{"branches", &r.Branches},
	}
}

// fill gives each table that the file does not have its default, and each
// table without a mode the mode keep: a present table replaces its default.
func (r *Retention) fill(defined func(table string) bool) {
	defaults := DefaultRetention()
	defaultRules := defaults.rules()
	for i, table := range r.rules() {
		switch {
		case !defined(table.name):
			*table.rule = *defaultRules[i].rule
		case table.rule.Mode == "":
			table.rule.Mode = RetentionKeep
		}
	}
}

// Age returns after as a duration; 0 when after is absent. Load has
// validated it.
func (r RetentionRule) Age() time.Duration {
	age, _ := parseAfter(r.After)
	return age
}

// parseAfter reads a time such as "30d", "12h" or "90m": a whole number that
// is not negative, then the unit d, h or m.
func parseAfter(s string) (time.Duration, error) {
	units := map[string]time.Duration{"d": 24 * time.Hour, "h": time.Hour, "m": time.Minute}
	if len(s) < 2 {
		return 0, fmt.Errorf("%q is not a time such as \"30d\", \"12h\" or \"90m\"", s)
	}
	unit, ok := units[s[len(s)-1:]]
	n, err := strconv.ParseUint(s[:len(s)-1], 10, 32)
	if !ok || err != nil {
		return 0, fmt.Errorf("%q is not a time such as \"30d\", \"12h\" or \"90m\"", s)
	}
	return time.Duration(n) * unit, nil
}

// The modes of a RetentionRule.
const (
	RetentionKeep   = "keep"
	RetentionDelete = "delete"
)

// RetentionRule is one table of [retention]: keep the data, or delete it
// after a time such as "30d", "12h" or "90m".
type RetentionRule struct {
	Mode  string `toml:"mode"`
	After string `toml:"after"`
}

// GitHubApp is the GitHub App istari pushes, opens pull requests and reads
// checks as (spec section 12). Without it the gh CLI's token is used.
type GitHubApp struct {
	AppID      int64  `toml:"app_id"`
	PrivateKey string `toml:"private_key"` // a path to the App's PEM key
}

// Daemon configures the long-running istari process.
type Daemon struct {
	DataDir           string `toml:"data_dir"`
	MaxConcurrentRuns int    `toml:"max_concurrent_runs"`
	// StopCheckpointTimeout limits the checkpoint a stopping run makes, as a
	// Go duration (spec section 4.2); "": the runner's default.
	StopCheckpointTimeout string `toml:"stop_checkpoint_timeout"`
	// DailyBudgetUSD caps what all runs of the installation spend in one
	// day (spec section 7.5); 0: no daily cap.
	DailyBudgetUSD float64 `toml:"daily_budget_usd"`
}

// StopCheckpoint returns daemon.stop_checkpoint_timeout; 0 when it is absent.
// Load has validated it.
func (d Daemon) StopCheckpoint() time.Duration {
	limit, _ := time.ParseDuration(d.StopCheckpointTimeout)
	return limit
}

// Defaults apply to every project; .istari/pipeline.toml overrides them.
type Defaults struct {
	MaxReviewRounds int                `toml:"max_review_rounds"`
	MaxAttempts     int                `toml:"max_attempts"`
	PlanGate        bool               `toml:"plan_gate"`
	Priority        string             `toml:"priority"`
	Zones           string             `toml:"zones"`
	Merge           Merge              `toml:"merge"`
	BudgetUSD       map[string]float64 `toml:"budget_usd"`
	// MaxRunTokens and MaxRunCostUSD limit one run (spec section 7.5): its
	// input plus output tokens and its cost. 0: no limit of its own.
	MaxRunTokens  int     `toml:"max_run_tokens"`
	MaxRunCostUSD float64 `toml:"max_run_cost_usd"`
	// MaxConcurrentRunsByRole limits claimed tasks at once per role; a role
	// that is not listed has no limit of its own.
	MaxConcurrentRunsByRole map[string]int `toml:"max_concurrent_runs_by_role"`
}

// Role is one [roles.<role>] table: the harness and the model of the role's
// runs. "": the default profile the harness adapter registers.
type Role struct {
	Harness         string `toml:"harness"`
	Model           string `toml:"model"`
	ReasoningEffort string `toml:"reasoning_effort"`
}

// Merge sets how pull requests are merged.
type Merge struct {
	// RequireCI sets the CI policy; nil means CI is required (spec section 4.8).
	RequireCI *bool `toml:"require_ci"`

	Mode        string `toml:"mode"`
	AutoMaxSize string `toml:"auto_max_size"`
	Method      string `toml:"method"`
	// AutoMaxLines and AutoMaxFiles limit, per ticket size, the changed lines
	// (additions plus deletions) and files of a pull request merged in auto
	// mode (spec section 4.8). A table overrides only the sizes it names.
	AutoMaxLines map[string]int `toml:"auto_max_lines"`
	AutoMaxFiles map[string]int `toml:"auto_max_files"`
}

// Slack holds the Slack app tokens and the operations channel.
// Token values may be references such as "env:SLACK_BOT_TOKEN".
type Slack struct {
	AppToken   string `toml:"app_token"`
	BotToken   string `toml:"bot_token"`
	OpsChannel string `toml:"ops_channel"`
}

// TUI configures `istari top`.
type TUI struct {
	Theme string `toml:"theme"`
}

// Report configures the morning report.
type Report struct {
	At string `toml:"at"`
}

// Project is one [[project]] entry.
type Project struct {
	Name    string        `toml:"name"`
	Repo    string        `toml:"repo"`
	Tickets Tickets       `toml:"tickets"`
	Slack   ProjectSlack  `toml:"slack"`
	Repos   []ProjectRepo `toml:"repos"`
	// Trusted are the tracker logins whose tickets are admitted without a
	// human and who may admit others' (spec section 4.5). Empty: everyone
	// with write access to the repository.
	Trusted []string `toml:"trusted"`
	// MaxConcurrentRuns limits claimed tasks at once in this project; nil
	// (the key absent) means no limit of its own.
	MaxConcurrentRuns *int `toml:"max_concurrent_runs"`
	// Admission says whether a trusted author alone admits a ticket (spec
	// section 4.5); empty (the key absent) means AdmissionTrusted.
	Admission Admission `toml:"admission"`
}

// Admission is a project's admission mode (spec section 4.5).
type Admission string

const (
	// AdmissionTrusted admits a trusted author's ticket on its own.
	AdmissionTrusted Admission = "trusted"
	// AdmissionLabel admits a ticket only by a trusted member's manual
	// admission or by inheritance from an admitted ticket.
	AdmissionLabel Admission = "label"
)

// UnmarshalText refuses an unknown mode, so the decoder reports its line.
func (a *Admission) UnmarshalText(text []byte) error {
	switch m := Admission(text); m {
	case AdmissionTrusted, AdmissionLabel:
		*a = m
		return nil
	}
	return fmt.Errorf("admission: %q is not one of %s, %s", text, AdmissionTrusted, AdmissionLabel)
}

// OrDefault returns the mode, AdmissionTrusted when the key was absent.
func (a Admission) OrDefault() Admission {
	if a == "" {
		return AdmissionTrusted
	}
	return a
}

// Tickets selects the ticket system of a project.
type Tickets struct {
	Provider string `toml:"provider"`
}

// ProjectSlack names the Slack channels and owner of a project.
type ProjectSlack struct {
	Work      string `toml:"work"`
	Decisions string `toml:"decisions"`
	Owner     string `toml:"owner"`
}

// ProjectRepo is one repository of a multi-repository project.
type ProjectRepo struct {
	Repo     string `toml:"repo"`
	Primary  bool   `toml:"primary"`
	DoneWhen string `toml:"done_when"` // merged (default) or released
	// Link is how the repository is linked to the primary one (spec section
	// 4.4): package, submodule, path or none. With none, soft dependencies
	// are unavailable until a human describes the link.
	Link string `toml:"link"`
}

// RepoList returns the project's repositories, the single-repository form
// (repo = "...") included as the primary one.
func (p Project) RepoList() []ProjectRepo {
	if len(p.Repos) == 0 && p.Repo != "" {
		return []ProjectRepo{{Repo: p.Repo, Primary: true}}
	}
	return p.Repos
}

// DataDirPath returns daemon.data_dir with a leading ~ expanded to the home directory.
func (d Daemon) DataDirPath() (string, error) {
	if d.DataDir == "~" || strings.HasPrefix(d.DataDir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, strings.TrimPrefix(d.DataDir, "~")), nil
	}
	return d.DataDir, nil
}

// DefaultPath returns ~/.config/istari/config.toml.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "istari", "config.toml"), nil
}

// Default returns the config of an installation without a config file: the
// values that apply when a key is omitted, which are those of the example in
// spec section 12.
func Default() Config {
	return Config{
		Daemon: Daemon{DataDir: "~/.local/share/istari", MaxConcurrentRuns: 4},
		Defaults: Defaults{
			MaxReviewRounds: 3,
			MaxAttempts:     3,
			Priority:        "P2",
			Zones:           "serialize",
			Merge: Merge{
				Mode: "after_approval", AutoMaxSize: "S", Method: "squash",
				AutoMaxLines: map[string]int{"XS": 50, "S": 200, "M": 500, "L": 1000},
				AutoMaxFiles: map[string]int{"XS": 3, "S": 10, "M": 20, "L": 40},
			},
			BudgetUSD: map[string]float64{"XS": 2, "S": 5, "M": 15, "L": 30},
		},
		TUI:       TUI{Theme: "terminal"},
		Report:    Report{At: "08:00"},
		Retention: DefaultRetention(),
	}
}

// DefaultRetention returns the [retention] of spec section 12: worktrees go
// at once when their ticket finishes (T11, T13), all other data is kept.
func DefaultRetention() Retention {
	keep := RetentionRule{Mode: RetentionKeep}
	return Retention{
		Events:      keep,
		Transcripts: keep,
		DaemonLog:   keep,
		Workspaces:  RetentionRule{Mode: RetentionDelete, After: "0m"},
		Repos:       keep,
		Branches:    keep,
	}
}

// Load reads and validates the config file at path. Omitted keys keep their
// defaults; a [defaults.budget_usd] table overrides only the sizes it names.
func Load(path string) (*Config, error) {
	cfg := Default()
	cfg.Retention = Retention{}
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	cfg.Retention.fill(func(table string) bool { return md.IsDefined("retention", table) })
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("config %s: unknown key %s", path, strings.Join(keys, ", "))
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}

	return &cfg, nil
}

// Scales from spec sections 4.7 (sizes) and 4.9 (priorities). XL never goes
// into work, so it is not a valid auto-merge limit or budget row.
var (
	workSizes  = WorkSizes()
	priorities = []string{"P0", "P1", "P2", "P3"}
	zoneModes  = []string{"serialize", "warn", "off"}
)

// WorkSizes are the ticket sizes that go into work (spec 4.7), the rows of
// the auto-merge and budget limits.
func WorkSizes() []string { return []string{"XS", "S", "M", "L"} }

// MergeModes are the values of a merge mode (spec 4.8).
func MergeModes() []string { return []string{"manual", "after_approval", "auto"} }

// MergeMethods are the values of a merge method (spec 12).
func MergeMethods() []string { return []string{"squash", "merge", "rebase"} }

func (c *Config) validate() error {
	var errs []error
	fail := func(key, format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: "+format, append([]any{key}, args...)...))
	}
	oneOf := func(key, value string, allowed []string) {
		if !slices.Contains(allowed, value) {
			fail(key, "%q is not one of %s", value, strings.Join(allowed, ", "))
		}
	}
	positive := func(key string, value int) {
		if value < 1 {
			fail(key, "must be positive, got %d", value)
		}
	}

	positive("daemon.max_concurrent_runs", c.Daemon.MaxConcurrentRuns)
	if s := c.Daemon.StopCheckpointTimeout; s != "" {
		if limit, err := time.ParseDuration(s); err != nil || limit <= 0 {
			fail("daemon.stop_checkpoint_timeout", "%q is not a positive duration such as \"15m\"", s)
		}
	}
	for _, limit := range []struct {
		key   string
		value float64
	}{
		{"daemon.daily_budget_usd", c.Daemon.DailyBudgetUSD},
		{"defaults.max_run_tokens", float64(c.Defaults.MaxRunTokens)},
		{"defaults.max_run_cost_usd", c.Defaults.MaxRunCostUSD},
	} {
		if limit.value < 0 {
			fail(limit.key, "must not be negative, got %v", limit.value)
		}
	}
	positive("defaults.max_review_rounds", c.Defaults.MaxReviewRounds)
	positive("defaults.max_attempts", c.Defaults.MaxAttempts)
	oneOf("defaults.priority", c.Defaults.Priority, priorities)
	oneOf("defaults.zones", c.Defaults.Zones, zoneModes)
	oneOf("defaults.merge.mode", c.Defaults.Merge.Mode, MergeModes())
	oneOf("defaults.merge.auto_max_size", c.Defaults.Merge.AutoMaxSize, workSizes)
	oneOf("defaults.merge.method", c.Defaults.Merge.Method, MergeMethods())
	for _, table := range []struct {
		key    string
		limits map[string]int
	}{
		{"defaults.merge.auto_max_lines", c.Defaults.Merge.AutoMaxLines},
		{"defaults.merge.auto_max_files", c.Defaults.Merge.AutoMaxFiles},
	} {
		for _, size := range slices.Sorted(maps.Keys(table.limits)) {
			key := table.key + "." + size
			oneOf(key, size, workSizes)
			positive(key, table.limits[size])
		}
	}
	for _, size := range slices.Sorted(maps.Keys(c.Defaults.BudgetUSD)) {
		key := "defaults.budget_usd." + size
		oneOf(key, size, workSizes)
		if c.Defaults.BudgetUSD[size] <= 0 {
			fail(key, "must be positive")
		}
	}
	for _, role := range slices.Sorted(maps.Keys(c.Defaults.MaxConcurrentRunsByRole)) {
		if c.Defaults.MaxConcurrentRunsByRole[role] < 1 {
			fail("defaults.max_concurrent_runs_by_role."+role, "must be positive, got %d", c.Defaults.MaxConcurrentRunsByRole[role])
		}
	}
	if _, err := time.Parse("15:04", c.Report.At); err != nil {
		fail("report.at", "%q is not a time of day HH:MM", c.Report.At)
	}
	for _, table := range c.Retention.Tables() {
		key := "retention." + table.Name
		oneOf(key+".mode", table.Rule.Mode, []string{RetentionKeep, RetentionDelete})
		switch after := table.Rule.After; {
		case table.Rule.Mode == RetentionDelete && after == "":
			fail(key+".after", "is required with mode %s", RetentionDelete)
		case table.Rule.Mode == RetentionKeep && after != "":
			fail(key+".after", "is not allowed with mode %s", RetentionKeep)
		case after != "":
			if _, err := parseAfter(after); err != nil {
				fail(key+".after", "%v", err)
			}
		}
	}

	names := map[string]bool{}
	for i, p := range c.Projects {
		key := fmt.Sprintf("project[%d].name", i)
		switch {
		case p.Name == "":
			fail(key, "is required")
		case names[p.Name]:
			fail(key, "%q is used by another project", p.Name)
		}
		names[p.Name] = true
		if p.Repo != "" && len(p.Repos) > 0 {
			fail(fmt.Sprintf("project[%d].repo", i), "set either repo or [[project.repos]], not both")
		}
		for j, r := range p.Repos {
			rkey := fmt.Sprintf("project[%d].repos[%d]", i, j)
			if r.DoneWhen != "" {
				oneOf(rkey+".done_when", r.DoneWhen, []string{"merged", "released"})
			}
			if r.Link != "" {
				oneOf(rkey+".link", r.Link, []string{"package", "submodule", "path", "none"})
			}
		}
		if p.MaxConcurrentRuns != nil && *p.MaxConcurrentRuns < 1 {
			fail(fmt.Sprintf("project[%d].max_concurrent_runs", i), "must be positive, got %d", *p.MaxConcurrentRuns)
		}
	}
	return errors.Join(errs...)
}
