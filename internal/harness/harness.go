// Package harness runs coding agents as external programs (spec section 7.3).
// A Harness starts one run without a terminal; its Session yields the run's
// events and its result. Adapters live in subpackages and register
// themselves, so the rest of istari depends only on this package.
package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// RunSpec is everything a harness needs to start one run.
type RunSpec struct {
	Workdir         string            // the ticket's worktree; the run starts there
	Brief           string            // the first message
	Instructions    string            // the role instruction (system prompt)
	Env             map[string]string // the agent's own variables (ISTARI_*); nothing else of the daemon's environment is passed
	Model           string
	ReasoningEffort string
	Permissions     Permissions
	MaxBudgetUSD    float64 // the harness-side spending cap; 0 means none
	// Guard is a command the harness runs before every shell command of the
	// agent, with the harness's hook input on stdin; exit status 2 denies
	// the command and its stderr tells the agent why (spec section 7.7:
	// the prohibitions are enforced by a harness hook). "" means none.
	Guard string
}

// EventKind is the kind of a harness event.
type EventKind string

// Event kinds.
const (
	EventMessage  EventKind = "message"   // text the agent wrote
	EventToolCall EventKind = "tool_call" // a tool the agent called
	EventUsage    EventKind = "usage"     // tokens of one model call
	// EventUsageLimit means the harness's account hit its usage limit: the
	// run cannot work until Reset (spec section 4.2). Text is the harness's
	// message.
	EventUsageLimit EventKind = "usage_limit"
)

// Event is one thing that happened in a run.
type Event struct {
	Kind      EventKind       `json:"kind"`
	Text      string          `json:"text,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	ToolInput json.RawMessage `json:"tool_input,omitempty"`
	Usage     Usage           `json:"usage,omitzero"`
	// Reset is when a usage limit ends, as the harness named it; zero: it
	// named no time.
	Reset time.Time `json:"reset,omitzero"`
}

// Usage counts tokens and cost.
type Usage struct {
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

// Add returns the sum of u and o.
func (u Usage) Add(o Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + o.InputTokens,
		OutputTokens:     u.OutputTokens + o.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + o.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + o.CacheWriteTokens,
		CostUSD:          u.CostUSD + o.CostUSD,
	}
}

// Result is how a run ended.
type Result struct {
	ExitCode  int    // the process exit code; -1 if it was killed by a signal
	Usage     Usage  // the run's totals
	SessionID string // for Resume
	Failed    bool   // the harness reported that the run ended in an error
	Reason    string // how the harness says the run ended, e.g. success or error_max_budget_usd
	// BudgetSpent means the harness ended the run at its own spending cap,
	// RunSpec.MaxBudgetUSD: a budget stop, not a failure of the agent.
	BudgetSpent bool
}

// Session is one running harness process.
type Session interface {
	// ID is the harness's session id, known once the harness reports it.
	ID() string
	// Events yields the run's events in order and closes when the process's
	// output ends.
	Events() <-chan Event
	// Send passes a human's reply into the running session.
	Send(msg string) error
	// Stop asks the process to end, and kills it after grace.
	Stop(grace time.Duration) error
	// Wait waits for the process to end and returns its result.
	Wait() (Result, error)
}

// Harness starts runs of one agent program.
type Harness interface {
	// Name is the name the config uses, in [roles.<role>] harness.
	Name() string
	Start(ctx context.Context, spec RunSpec) (Session, error)
	// Check tells whether the harness can run here (istari doctor).
	Check(ctx context.Context) error
}

// HookCall is what a guard hook is asked about: a shell command, or the file
// a file tool writes; both empty for any other tool.
type HookCall struct {
	Command string   // the shell command line
	Path    string   // the file a file tool writes
	Paths   []string // all source and destination paths of a patch
	Cwd     string   // where the agent works
}

// HookReader is a harness that reads its own hook input for RunSpec.Guard.
// The guard command it runs gets "--harness <name>" appended, so istari
// knows whose input it reads. To read hook input is not to state that the
// harness runs the guard: GuardHook states that.
type HookReader interface {
	ReadHook(raw []byte) (HookCall, error)
}

// GuardHook is a HookReader that states whether it runs RunSpec.Guard as
// a hook before each shell command and file write of the agent.
type GuardHook interface {
	HookReader
	// RunsGuard reports whether Start installs RunSpec.Guard as a hook
	// before each shell command and file write of the agent.
	RunsGuard() bool
}

// CheckGuard tells whether h runs the git guard: nil for a GuardHook whose
// RunsGuard is true, else an error that names h and says what to do. A
// harness that cannot run the guard gets no runs (spec sections 7.3 and 7.7).
func CheckGuard(h Harness) error {
	if g, ok := h.(GuardHook); !ok || !g.RunsGuard() {
		return fmt.Errorf("harness %s cannot run the git guard as a hook (spec section 7.7); for its roles, set [roles.<role>] harness in the installation config to one that runs the guard (spec section 12); istari doctor shows which harnesses pass", h.Name())
	}
	return nil
}

// Usable tells whether h can run here with the git guard: CheckGuard's
// error, else h.Check's error.
func Usable(ctx context.Context, h Harness) error {
	if err := CheckGuard(h); err != nil {
		return err
	}
	return h.Check(ctx)
}

// Resumer is a harness that can continue an earlier session. It speeds up
// continuation but is not required (spec section 7.3).
type Resumer interface {
	Resume(ctx context.Context, sessionID string, spec RunSpec) (Session, error)
}

// ErrSendNotSupported means the session cannot take input while it runs.
var ErrSendNotSupported = errors.New("harness: this session does not accept messages while it runs; resume it instead")

// Permissions is the permission set of a run (spec section 7.3), in a form
// that does not depend on a harness. A run may always read its worktree; it
// may do only what the set names besides. The harness refuses every other
// tool and asks nobody. Each adapter translates the set into its own syntax.
type Permissions struct {
	WriteWorktree bool      // the run may write its worktree: the implementer only
	Files         []string  // absolute paths of single files the run may write, such as the result file
	Commands      []Command // the shell commands the run may run
	// ReadDirs are absolute directories outside the worktree the run may
	// read and may not write: the checkouts of the other repositories of
	// the project (spec sections 7.2 and 7.3).
	ReadDirs []string
}

// Command is a shell command a run may run: its leading words, with any
// arguments after them, or, when Exact, these words and nothing more.
type Command struct {
	Words string // e.g. "git log" or "git fetch origin main"
	Exact bool   // whether the command must be these words with no arguments
}

// Pattern gives the command as a shell pattern: its words for an exact
// command, "<words> *" for a prefix command.
func (c Command) Pattern() string {
	if c.Exact {
		return c.Words
	}
	return c.Words + " *"
}

// Clone returns a copy of p that shares no slice with it.
func (p Permissions) Clone() Permissions {
	p.Files = slices.Clone(p.Files)
	p.Commands = slices.Clone(p.Commands)
	p.ReadDirs = slices.Clone(p.ReadDirs)
	return p
}

// RefusalNoter is a harness that tells the agent, in the brief section
// "Commands you may run", how it refuses a command (spec section 7.3).
type RefusalNoter interface {
	RefusalNote() string
}

// Profile is how one role runs: which harness, model and permissions.
type Profile struct {
	Harness         string
	Model           string
	ReasoningEffort string
	Permissions     Permissions
}

// Apply fills the profile's settings into a run spec.
func (p Profile) Apply(spec RunSpec) RunSpec {
	spec.Model = p.Model
	spec.ReasoningEffort = p.ReasoningEffort
	spec.Permissions = p.Permissions.Clone()
	return spec
}

// Registry holds the registered harnesses and the default profiles their
// adapters give. The adapters register into one Registry of the process
// (Register, RegisterDefaults); a test makes its own with NewRegistry.
type Registry struct {
	mu        sync.Mutex // serializes the access to harnesses and defaults
	harnesses map[string]Harness
	defaults  map[string]map[string]Profile // by harness name, then by role
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{harnesses: map[string]Harness{}, defaults: map[string]map[string]Profile{}}
}

// process is the registry the adapters register into from init.
var process = NewRegistry()

// RegisterDefaults records the default profiles, by role, that the adapter
// of the harness name gives. When two adapters give a profile for one role,
// the one of the harness first by name is used, whatever the order of the
// calls (spec section 7.2).
func (r *Registry) RegisterDefaults(name string, profiles map[string]Profile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defaults[name] = maps.Clone(profiles)
}

// Defaults returns the roles' default profiles, by role.
func (r *Registry) Defaults() map[string]Profile {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]Profile{}
	for _, name := range slices.Backward(slices.Sorted(maps.Keys(r.defaults))) {
		maps.Copy(out, r.defaults[name]) // the harness first by name copies last and wins
	}
	return out
}

// RoleSetting is how the installation config sets a role to run (spec
// section 12, [roles.<role>]). "": the default profile's value.
type RoleSetting struct {
	Harness         string
	Model           string
	ReasoningEffort string
}

// Profiles returns the profile of each role (spec section 7.2): the default
// profile, with the settings by role over it. A set harness gives its own
// default profile of the role; a harness that no adapter registered is an
// error that names the registered ones.
func (r *Registry) Profiles(settings map[string]RoleSetting) (map[string]Profile, error) {
	profiles := r.Defaults()
	for _, role := range slices.Sorted(maps.Keys(settings)) {
		set, p := settings[role], profiles[role]
		if _, known := profiles[role]; !known {
			return nil, fmt.Errorf("harness: roles.%s: no adapter gives a profile for this role; the roles are %s", role, strings.Join(slices.Sorted(maps.Keys(profiles)), ", "))
		}
		if set.Harness != "" {
			var err error
			if p, err = r.defaultOf(set.Harness, role); err != nil {
				return nil, err
			}
		}
		if set.Model != "" {
			p.Model = set.Model
		}
		if set.ReasoningEffort != "" {
			p.ReasoningEffort = set.ReasoningEffort
		}
		profiles[role] = p
	}
	return profiles, nil
}

// defaultOf returns the default profile of the role that the adapter of the
// harness name registered.
func (r *Registry) defaultOf(name, role string) (Profile, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.harnesses[name]; !ok {
		names := slices.Sorted(maps.Keys(r.harnesses))
		return Profile{}, fmt.Errorf("harness: roles.%s: no adapter registered the harness %q; the registered harnesses are %s", role, name, strings.Join(names, ", "))
	}
	p, ok := r.defaults[name][role]
	if !ok {
		return Profile{}, fmt.Errorf("harness: roles.%s: the harness %q gives no profile for this role; set another harness or remove the key", role, name)
	}
	return p, nil
}

// Register makes a harness available by its name.
func (r *Registry) Register(h Harness) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.harnesses[h.Name()]; dup {
		panic(fmt.Sprintf("harness: %s registered twice", h.Name()))
	}
	r.harnesses[h.Name()] = h
}

// Get returns a registered harness.
func (r *Registry) Get(name string) (Harness, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.harnesses[name]
	if !ok {
		return nil, fmt.Errorf("harness: no harness named %q", name)
	}
	return h, nil
}

// All returns the registered harnesses ordered by name.
func (r *Registry) All() []Harness {
	r.mu.Lock()
	defer r.mu.Unlock()
	all := slices.Collect(maps.Values(r.harnesses))
	slices.SortFunc(all, func(a, b Harness) int { return strings.Compare(a.Name(), b.Name()) })
	return all
}

// RegisterDefaults records in the process's registry the default profiles
// of the harness name; an adapter calls it from init.
func RegisterDefaults(name string, profiles map[string]Profile) {
	process.RegisterDefaults(name, profiles)
}

// Profiles returns the profile of each role from the process's registry, with
// the settings by role over the defaults (Registry.Profiles).
func Profiles(settings map[string]RoleSetting) (map[string]Profile, error) {
	return process.Profiles(settings)
}

// Register makes a harness available in the process's registry by its name.
// Adapters call it from init.
func Register(h Harness) { process.Register(h) }

// Get returns a harness of the process's registry.
func Get(name string) (Harness, error) { return process.Get(name) }

// All returns the harnesses of the process's registry ordered by name.
func All() []Harness { return process.All() }
