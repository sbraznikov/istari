// Package pipeline reads a repository's pipeline (.istari/pipeline.toml, spec
// sections 4.3 and 12), expands it into the tasks of a ticket and moves the
// ticket along as they complete.
package pipeline

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
)

// Path is where a repository keeps its pipeline.
const Path = ".istari/pipeline.toml"

// Stages that code performs itself: every pipeline has them, declared or not.
const (
	StageVerify = "verify" // CI is green
	StageMerge  = "merge"  // code merges
)

// Roles of tasks that no agent runs.
const (
	RoleHuman  = "human"  // a person approves: a gate
	RoleVerify = "verify" // code waits for the checks
	RoleMerge  = "merge"  // code merges
	// RoleGitHubReview is a human approval given as a GitHub review (spec
	// section 4.3): not a gate of istari gate approve.
	RoleGitHubReview = "github_review"
)

// AgentRoles are the roles agents run (spec section 7.1).
var AgentRoles = []string{"refiner", "planner", "implementer", "reviewer"}

// Stage is one stage of a pipeline.
type Stage struct {
	Name      string   `toml:"name"`
	Role      string   `toml:"role"`
	Kind      string   `toml:"kind"` // "" (an agent's), human, verify or merge
	Needs     []string `toml:"-"`
	Gate      *bool    `toml:"gate"` // plan stage: overrides plan_gate
	Via       string   `toml:"via"`
	Isolation string   `toml:"isolation"`
	Timeout   string   `toml:"timeout"`
	Standard  string   `toml:"standard"`

	line int // where the stage starts in its file; 0 for built-in ones
}

// Limits are the [limits] of a pipeline; zero means the global default.
type Limits struct {
	MaxAttempts     int    `toml:"max_attempts"`
	MaxReviewRounds int    `toml:"max_review_rounds"`
	MaxSize         string `toml:"max_size"`
	Questions       string `toml:"questions"`
	MaxAssumptions  int    `toml:"max_assumptions"`
	SelfReview      *bool  `toml:"self_review"`
}

// Pipeline is a repository's pipeline.
type Requests struct {
	Owner       string `toml:"owner"`
	Coordinator string `toml:"coordinator"`
	Language    string `toml:"language"`
	GoFormat    bool   `toml:"go_format"`
}

type Pipeline struct {
	Requests Requests `toml:"requests"`
	Delivery struct {
		Mode            string `toml:"mode"`
		TargetBranch    string `toml:"target_branch"`
		TargetCITimeout string `toml:"target_ci_timeout"`
	} `toml:"delivery"`
	Limits Limits         `toml:"limits"`
	Checks Checks         `toml:"-"`
	Merge  map[string]any `toml:"merge"`
	Stages []Stage        `toml:"stage"`
}

// Default is the pipeline of spec section 4.3, for a repository without a file.
func Default() Pipeline {
	return Pipeline{Stages: []Stage{
		{Name: "refine", Role: "refiner"},
		{Name: "plan", Role: "planner", Needs: []string{"refine"}},
		{Name: "implement", Role: "implementer", Needs: []string{"plan"}},
		{Name: StageVerify, Kind: RoleVerify, Needs: []string{"implement"}},
		{Name: "review", Role: "reviewer", Needs: []string{"implement", StageVerify}},
		{Name: "approve", Kind: RoleHuman, Via: "github_review", Needs: []string{"review"}},
		{Name: StageMerge, Kind: RoleMerge, Needs: []string{"approve"}},
	}}
}

// Parse reads a pipeline file. The stages it lists are the pipeline's, in
// order; the code stages verify and merge are added when it does not list
// them: verify after implement, merge after the last stage.
func Parse(data []byte) (Pipeline, error) {
	// A stage that names no needs follows the stage before it; needs = []
	// runs it in parallel (spec section 4.3: stages can be made parallel).
	var raw struct {
		Checks map[string]any `toml:"checks"`
		Stages []struct {
			Needs   *[]string `toml:"needs"`
			Harness *string   `toml:"harness"` // refused, see below
		} `toml:"stage"`
	}
	if _, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&raw); err != nil {
		var perr toml.ParseError
		if errors.As(err, &perr) {
			return Pipeline{}, fmt.Errorf("%s line %d: %s", Path, perr.Position.Line, perr.Message)
		}
		return Pipeline{}, fmt.Errorf("%s: %w", Path, err)
	}
	var p Pipeline
	if _, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&p); err != nil {
		var perr toml.ParseError
		if errors.As(err, &perr) {
			return Pipeline{}, fmt.Errorf("%s line %d: %s", Path, perr.Position.Line, perr.Message)
		}
		return Pipeline{}, fmt.Errorf("%s: %w", Path, err)
	}
	checks, err := parseChecks(data, raw.Checks)
	if err != nil {
		return Pipeline{}, err
	}
	p.Checks = checks
	if len(p.Stages) == 0 { // a file of limits and checks keeps the default stages
		p.Stages = Default().Stages
		return p, nil
	}
	for i := range p.Stages {
		switch {
		case raw.Stages[i].Needs != nil:
			p.Stages[i].Needs = *raw.Stages[i].Needs
		case i > 0:
			p.Stages[i].Needs = []string{p.Stages[i-1].Name}
		}
	}
	lines := strings.Split(string(data), "\n")
	headers := 0
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "[[stage]]") && headers < len(p.Stages) {
			p.Stages[headers].line = i + 1
			headers++
		}
	}
	// A slot belongs to one harness, so the installation config sets the
	// harness per role, not a stage (spec sections 7.2 and 12).
	for i, s := range p.Stages {
		if raw.Stages[i].Harness != nil {
			role := s.Role
			if role == "" {
				role = "<role>"
			}
			s.line = keyLine(lines, s.line, "harness")
			return Pipeline{}, fmt.Errorf("%s: the stage key harness is refused: set the harness of the role in the installation config, [roles.%s] (spec section 12)", s.at(), role)
		}
	}
	names := func() []string {
		var out []string
		for _, s := range p.Stages {
			out = append(out, s.Name)
		}
		return out
	}
	if !slices.Contains(names(), StageVerify) {
		if i := slices.Index(names(), "implement"); i >= 0 {
			p.Stages = slices.Insert(p.Stages, i+1, Stage{Name: StageVerify, Kind: RoleVerify, Needs: []string{"implement"}})
		}
	}
	if !slices.Contains(names(), StageMerge) && len(p.Stages) > 0 {
		p.Stages = append(p.Stages, Stage{Name: StageMerge, Kind: RoleMerge, Needs: []string{p.Stages[len(p.Stages)-1].Name}})
	}
	return p, nil
}

// keyLine is the line of key in the table whose header is at line header
// (1-based): the first line after the header, before the next table header,
// that sets key. It is header when no such line is found.
func keyLine(lines []string, header int, key string) int {
	if header == 0 {
		return 0
	}
	for i := header; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "[") {
			break
		}
		if name, _, ok := strings.Cut(line, "="); ok && strings.TrimSpace(name) == key {
			return i + 1
		}
	}
	return header
}

// at names where a stage is, for an error.
func (s Stage) at() string {
	if s.line == 0 {
		return fmt.Sprintf("stage %q", s.Name)
	}
	return fmt.Sprintf("%s line %d: stage %q", Path, s.line, s.Name)
}

// role is the role of the stage's task.
func (s Stage) role() string {
	switch {
	case s.Kind == RoleHuman && s.Via == "github_review":
		return RoleGitHubReview
	case s.Kind != "":
		return s.Kind
	}
	return s.Role
}

// Warnings reports configurations that load but are likely a mistake.
// An explicit early review dependency is supported (spec section 4.3).
func (p Pipeline) Warnings() []string {
	return nil
}

// Validate checks the stages: a name each, once; a known role or kind;
// needs that name stages; no cycle. It checks the [limits] values too: a
// mistyped questions such as "Hold" would act as decide and let agents
// record assumptions (spec 7.1, 7.7).
// And it checks the [merge] keys the merge stage reads: a mistyped
// irreversible_paths would let auto mode merge what it protects (spec 4.8).
func (p Pipeline) Validate() error {
	if q := p.Requests; q != (Requests{}) && (strings.TrimSpace(q.Owner) == "" || (q.Language != "ru" && q.Language != "en")) {
		return fmt.Errorf("requests requires owner and language ru or en")
	}
	if p.Delivery.Mode != "" && p.Delivery.Mode != "pull_request" && p.Delivery.Mode != "direct" {
		return fmt.Errorf("%s: delivery.mode must be pull_request or direct", Path)
	}
	if p.Delivery.Mode == "direct" && p.Delivery.TargetBranch == "" {
		return fmt.Errorf("%s: delivery.target_branch is required for direct mode", Path)
	}
	if p.Delivery.TargetCITimeout != "" {
		d, err := time.ParseDuration(p.Delivery.TargetCITimeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("%s: delivery.target_ci_timeout must be a positive duration", Path)
		}
	}
	if err := p.validateLimits(); err != nil {
		return err
	}
	if err := p.validateMerge(); err != nil {
		return err
	}
	index := map[string]Stage{}
	for _, s := range p.Stages {
		switch {
		case s.Name == "":
			return fmt.Errorf("%s line %d: a stage needs a name", Path, s.line)
		case index[s.Name].Name != "":
			return fmt.Errorf("%s: a second stage named %q", s.at(), s.Name)
		case s.Kind == "" && !slices.Contains(AgentRoles, s.Role):
			return fmt.Errorf("%s: role %q is not one of %s", s.at(), s.Role, strings.Join(AgentRoles, ", "))
		case s.Kind != "" && !slices.Contains([]string{RoleHuman, RoleVerify, RoleMerge}, s.Kind):
			return fmt.Errorf("%s: kind %q is not human, verify or merge", s.at(), s.Kind)
		}
		index[s.Name] = s
	}
	for _, s := range p.Stages {
		for _, n := range s.Needs {
			if _, ok := index[n]; !ok {
				return fmt.Errorf("%s: needs %q, which is no stage", s.at(), n)
			}
		}
	}
	// A cycle: a stage reached again while its needs are walked.
	const (
		walking = 1
		done    = 2
	)
	mark := map[string]int{}
	var walk func(name string, path []string) error
	walk = func(name string, path []string) error {
		switch mark[name] {
		case walking:
			return fmt.Errorf("%s: a cycle of needs: %s", index[name].at(), strings.Join(append(path, name), " → "))
		case done:
			return nil
		}
		mark[name] = walking
		for _, n := range index[name].Needs {
			if err := walk(n, append(path, name)); err != nil {
				return err
			}
		}
		mark[name] = done
		return nil
	}
	for _, s := range p.Stages {
		if err := walk(s.Name, nil); err != nil {
			return err
		}
	}
	return nil
}

// Settings are the values that decide how a ticket goes through the
// pipeline: the repository's, else the installation's defaults.
type Settings struct {
	Delivery        core.DeliverySettings
	MaxSize         string // tickets larger than this are split before T4; "L" by default
	SelfReview      bool   // the implementer reviews its own work before the pull request; true by default
	PlanGate        bool
	MaxReviewRounds int
	MaxAttempts     int
	Questions       string // decide or hold (spec 7.1); "decide" by default
	MaxAssumptions  int    // assumptions per ticket (spec 7.7); 3 by default
	Merge           MergeSettings
}

// MergeSettings say how the merge stage merges (spec section 4.8): the
// installation's [defaults.merge], overridden by the pipeline's [merge].
type MergeSettings struct {
	RequireCI bool // CI must pass before verification and merge.

	Mode   string // manual, after_approval (the default) or auto
	Method string // squash (the default), merge or rebase
	// AutoMaxSize, AutoMaxLines, AutoMaxFiles and IrreversiblePaths bound
	// what auto mode merges without a human; a size without a line or file
	// limit has none.
	AutoMaxSize       string
	AutoMaxLines      map[string]int
	AutoMaxFiles      map[string]int
	IrreversiblePaths []string
}

// Merge modes (spec section 4.8).
const (
	MergeManual        = "manual"
	MergeAfterApproval = "after_approval"
	MergeAuto          = "auto"
)

// Settings resolves the pipeline's values over the installation's defaults.
// The pipeline must pass Validate before Settings is called.
func (p Pipeline) Settings(global config.Defaults) Settings {
	s := Settings{MaxSize: "L", SelfReview: p.Limits.SelfReview == nil || *p.Limits.SelfReview, PlanGate: global.PlanGate, MaxReviewRounds: global.MaxReviewRounds, MaxAttempts: global.MaxAttempts}
	s.Delivery = core.DeliverySettings{Mode: "pull_request", TargetBranch: p.Delivery.TargetBranch, TargetCITimeout: 30 * time.Minute}
	if p.Delivery.Mode != "" {
		s.Delivery.Mode = p.Delivery.Mode
	}
	if p.Delivery.TargetCITimeout != "" {
		// Validate has checked the positive duration (spec section 4.3), so parsing cannot fail.
		s.Delivery.TargetCITimeout, _ = time.ParseDuration(p.Delivery.TargetCITimeout)
	}
	if p.Limits.MaxSize != "" {
		s.MaxSize = p.Limits.MaxSize
	}
	if p.Limits.MaxReviewRounds > 0 {
		s.MaxReviewRounds = p.Limits.MaxReviewRounds
	}
	if p.Limits.MaxAttempts > 0 {
		s.MaxAttempts = p.Limits.MaxAttempts
	}
	s.Questions, s.MaxAssumptions = "decide", 3
	if p.Limits.Questions != "" {
		s.Questions = p.Limits.Questions
	}
	if p.Limits.MaxAssumptions > 0 {
		s.MaxAssumptions = p.Limits.MaxAssumptions
	}
	for _, st := range p.Stages {
		if st.Name == "plan" && st.Gate != nil {
			s.PlanGate = *st.Gate
		}
	}
	s.Merge = p.mergeSettings(global.Merge)
	return s
}

// mergeSettings resolves the pipeline's [merge] over the installation's
// [defaults.merge], whose defaults config.Default gives; Validate has checked
// the types of the pipeline's keys.
func (p Pipeline) mergeSettings(global config.Merge) MergeSettings {
	m := MergeSettings{Mode: global.Mode, Method: global.Method, AutoMaxSize: global.AutoMaxSize,
		AutoMaxLines: global.AutoMaxLines, AutoMaxFiles: global.AutoMaxFiles}
	m.RequireCI = true
	if global.RequireCI != nil {
		m.RequireCI = *global.RequireCI
	}
	if v, ok := p.Merge["require_ci"].(bool); ok {
		m.RequireCI = v
	}
	for key, into := range map[string]*string{"mode": &m.Mode, "method": &m.Method, "auto_max_size": &m.AutoMaxSize} {
		if v, ok := p.Merge[key].(string); ok {
			*into = v
		}
	}
	// Validate has refused any irreversible_paths that is not a string list.
	m.IrreversiblePaths, _ = stringList(p.Merge["irreversible_paths"])
	return m
}

// validateLimits checks the [limits] values Settings reads. An unset value
// is valid: it means the default.
func (p Pipeline) validateLimits() error {
	for _, k := range []struct {
		key, value string
		allowed    []string
	}{
		{"questions", p.Limits.Questions, questionsModes()},
		{"max_size", p.Limits.MaxSize, core.Sizes()},
	} {
		if k.value != "" && !slices.Contains(k.allowed, k.value) {
			return fmt.Errorf("%s: limits.%s = %s is not one of %s", Path, k.key, k.value, strings.Join(k.allowed, ", "))
		}
	}
	for _, k := range []struct {
		key   string
		value int
	}{
		{"max_attempts", p.Limits.MaxAttempts},
		{"max_review_rounds", p.Limits.MaxReviewRounds},
		{"max_assumptions", p.Limits.MaxAssumptions},
	} {
		if k.value < 0 {
			return fmt.Errorf("%s: limits.%s = %d is negative: give 0 for the default or a positive number", Path, k.key, k.value)
		}
	}
	return nil
}

// questionsModes are the values of [limits] questions (spec 7.1).
func questionsModes() []string { return []string{"decide", "hold"} }

// validateMerge checks the [merge] keys mergeSettings reads.
func (p Pipeline) validateMerge() error {
	if v, ok := p.Merge["require_ci"]; ok {
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s: merge.require_ci = %v is not a boolean", Path, v)
		}
	}
	for _, k := range []struct {
		key     string
		allowed []string
	}{
		{"mode", config.MergeModes()},
		{"method", config.MergeMethods()},
		{"auto_max_size", config.WorkSizes()},
	} {
		v, ok := p.Merge[k.key]
		if !ok {
			continue
		}
		if s, isString := v.(string); !isString || !slices.Contains(k.allowed, s) {
			return fmt.Errorf("%s: merge.%s = %v is not one of %s", Path, k.key, v, strings.Join(k.allowed, ", "))
		}
	}
	if _, ok := stringList(p.Merge["irreversible_paths"]); !ok {
		return fmt.Errorf("%s: merge.irreversible_paths is not a list of path patterns such as [\"migrations/**\"]", Path)
	}
	return nil
}

// stringList reads a TOML array of strings; ok is false for anything else
// but an absent value.
func stringList(v any) (out []string, ok bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, v == nil
	}
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// TaskSpec is one task a ticket gets when its work starts.
type TaskSpec struct {
	Stage string
	Role  string
	Needs []string // stage names
}

// PlanApproval is the stage of the plan gate: a human approves the plan
// before the implementer starts (spec section 4.3, plan_gate).
const PlanApproval = "plan-approval"

// Expand returns the tasks of a ticket whose work starts (T3), in order.
// Stages before planning (refine) are done by then and are left out, as are
// the needs on them. With the plan gate, a human's task follows the plan and
// whatever needed the plan needs the approval instead.
func (p Pipeline) Expand(s Settings) []TaskSpec {
	skipped := map[string]bool{}
	var out []TaskSpec
	for _, st := range p.Stages {
		if st.role() == "refiner" {
			skipped[st.Name] = true
			continue
		}
		var needs []string
		for _, n := range st.Needs {
			switch {
			case skipped[n]:
			case n == "plan" && s.PlanGate:
				needs = append(needs, PlanApproval)
			default:
				needs = append(needs, n)
			}
		}
		out = append(out, TaskSpec{Stage: st.Name, Role: st.role(), Needs: needs})
		if st.Name == "plan" && s.PlanGate {
			out = append(out, TaskSpec{Stage: PlanApproval, Role: RoleHuman, Needs: []string{"plan"}})
		}
	}
	return out
}
