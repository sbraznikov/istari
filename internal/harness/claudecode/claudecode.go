// Package claudecode is the harness adapter for Claude Code (spec section
// 7.3): it starts `claude --print` without a terminal and reads its
// stream-json output.
package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sbraznikov/istari/internal/harness"
)

// Name is the harness name in the config.
const Name = "claude-code"

// Options configures the adapter.
type Options struct {
	Binary string // default "claude", looked up in PATH
	// Clock places a usage limit's reset time, which Claude Code names only
	// as a time of day; nil: time.Now.
	Clock func() time.Time
}

// budgetSpent is the result subtype of a run Claude Code ended at its
// --max-budget-usd.
const budgetSpent = "error_max_budget_usd"

// readGrace is how long the output may stay open after the harness exited:
// a background process the agent started can hold it; then it is closed.
const readGrace = 2 * time.Second

// Harness starts Claude Code runs.
type Harness struct {
	binary string
	clock  func() time.Time
}

var (
	_ harness.Harness      = (*Harness)(nil)
	_ harness.Resumer      = (*Harness)(nil)
	_ harness.RefusalNoter = (*Harness)(nil)
)

func init() {
	harness.Register(New(Options{}))
	harness.RegisterDefaults(Name, DefaultProfiles())
}

// New returns the adapter.
func New(opts Options) *Harness {
	if opts.Binary == "" {
		opts.Binary = "claude"
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	return &Harness{binary: opts.Binary, clock: opts.Clock}
}

// Name implements harness.Harness.
func (h *Harness) Name() string { return Name }

// DefaultProfiles are the roles' settings where the installation config's
// [roles.<role>] does not set them (spec sections 7.1, 7.2 and 7.3).
func DefaultProfiles() map[string]harness.Profile {
	readOnly := []harness.Command{{Words: "istari"}, {Words: "git log"}, {Words: "git diff"}, {Words: "git show"}}
	profile := func(p harness.Permissions) harness.Profile {
		return harness.Profile{Harness: Name, Model: "claude-opus-5-5", Permissions: p}
	}
	return map[string]harness.Profile{
		"refiner": profile(harness.Permissions{Commands: slices.Clone(readOnly)}),
		"planner": profile(harness.Permissions{Commands: slices.Clone(readOnly)}),
		// The reviewer may see what the main branch has now (spec 7.3).
		"reviewer":    profile(harness.Permissions{Commands: slices.Concat(readOnly, []harness.Command{{Words: "git fetch origin main", Exact: true}})}),
		"implementer": profile(harness.Permissions{WriteWorktree: true, Commands: []harness.Command{{Words: "istari"}, {Words: "git"}}}),
	}
}

// permissionArgs translates the permission set into --permission-mode and
// --allowedTools (spec 7.3, Claude Code mapping). In dontAsk mode a tool
// that no rule allows is refused and nobody is asked.
func permissionArgs(p harness.Permissions) []string {
	mode, tools := "dontAsk", []string{"Read"}
	if p.WriteWorktree {
		mode = "acceptEdits"
		tools = append(tools, "Edit", "Write")
	}
	tools = append(tools, "Grep", "Glob")
	for _, c := range p.Commands {
		tools = append(tools, "Bash("+c.Pattern()+")")
	}
	for _, path := range p.Files {
		// An absolute path gives the rule //<path>: Claude Code reads one
		// leading slash as relative to the settings file.
		tools = append(tools, "Write(/"+path+")", "Edit(/"+path+")")
	}
	args := append([]string{"--permission-mode", mode, "--allowedTools"}, tools...)
	if len(p.ReadDirs) == 0 {
		return args
	}
	// A read-only directory is added, and a deny rule for each write to it
	// ranks above an allow rule and above acceptEdits (spec 7.3).
	var deny []string
	for _, dir := range p.ReadDirs {
		deny = append(deny, "Edit(/"+dir+"/**)", "Write(/"+dir+"/**)")
	}
	args = append(append(args, "--add-dir"), p.ReadDirs...)
	return append(append(args, "--disallowedTools"), deny...)
}

// RefusalNote implements harness.RefusalNoter: how Claude Code in dontAsk
// mode refuses a command (spec 7.3, Claude Code mapping).
func (h *Harness) RefusalNote() string {
	return "Run each `istari` command on its own, not chained with other commands by `;`, `&&` or `|`: a chain is denied whole when one of its parts is. " +
		"A denied command denies only that command: the others, and the `istari` commands that submit your result and `istari complete` above all, still work."
}

// Check implements harness.Harness: the binary must exist and run.
func (h *Harness) Check(ctx context.Context) error {
	path, err := exec.LookPath(h.binary)
	if err != nil {
		return fmt.Errorf("%s: the %q binary was not found in PATH; install Claude Code (https://docs.claude.com/claude-code) or put it on the daemon's PATH", Name, h.binary)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = environment(harness.RunSpec{}) // the environment a run gets
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %s --version failed: %v: %s", Name, path, err, out)
	}
	return nil
}

// Start implements harness.Harness.
func (h *Harness) Start(ctx context.Context, spec harness.RunSpec) (harness.Session, error) {
	return h.start(ctx, spec, "")
}

// Resume implements harness.Resumer: the brief is sent into the old session.
func (h *Harness) Resume(ctx context.Context, sessionID string, spec harness.RunSpec) (harness.Session, error) {
	if sessionID == "" {
		return nil, errors.New("claudecode: resume needs a session id")
	}
	return h.start(ctx, spec, sessionID)
}

// args builds the command line of spec section 7.3. stream-json output with
// --print requires --verbose. The brief comes last, after --, so that it is
// never read as a flag.
func args(spec harness.RunSpec, resume string) []string {
	a := []string{"--print", "--output-format", "stream-json", "--verbose"}
	if resume != "" {
		a = append(a, "--resume", resume)
	}
	if spec.Instructions != "" {
		a = append(a, "--append-system-prompt", spec.Instructions)
	}
	if spec.Model != "" {
		a = append(a, "--model", spec.Model)
	}
	a = append(a, permissionArgs(spec.Permissions)...)
	if spec.MaxBudgetUSD > 0 {
		a = append(a, "--max-budget-usd", strconv.FormatFloat(spec.MaxBudgetUSD, 'f', -1, 64))
	}
	if spec.Guard != "" {
		// Settings given on the command line rank above the repository's,
		// so a file in the worktree cannot switch the hook off.
		settings, _ := json.Marshal(map[string]any{
			"disableAllHooks": false,
			"hooks": map[string]any{"PreToolUse": []any{map[string]any{
				"matcher": hookMatcher,
				"hooks":   []any{map[string]string{"type": "command", "command": spec.Guard + " --harness " + Name}},
			}}},
		})
		a = append(a, "--settings", string(settings))
	}
	return append(a, "--", spec.Brief)
}

// hookMatcher are the tools the guard sees: the shell, and the file tools,
// which could write into a git directory.
const hookMatcher = "Bash|Write|Edit|MultiEdit|NotebookEdit"

// RunsGuard reports whether Start installs RunSpec.Guard as a hook: it is
// always true, Start installs it as a PreToolUse hook for the shell and the
// file tools (harness.GuardHook).
func (h *Harness) RunsGuard() bool { return true }

// ReadHook implements harness.HookReader: Claude Code's PreToolUse input.
func (h *Harness) ReadHook(raw []byte) (harness.HookCall, error) {
	var in struct {
		Tool  string `json:"tool_name"`
		Cwd   string `json:"cwd"`
		Input struct {
			Command      string `json:"command"`
			FilePath     string `json:"file_path"`
			NotebookPath string `json:"notebook_path"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return harness.HookCall{}, fmt.Errorf("claudecode: the hook input: %w", err)
	}
	call := harness.HookCall{Cwd: in.Cwd}
	switch in.Tool {
	case "Bash":
		call.Command = in.Input.Command
	case "Write", "Edit", "MultiEdit":
		call.Path = in.Input.FilePath
	case "NotebookEdit":
		call.Path = in.Input.NotebookPath
	}
	return call, nil
}

// baseEnv are the variables of the daemon's environment a harness needs to
// run at all; passPrefixes are those of the model provider and of the
// harness itself. Everything else, such as the Slack, tracker or GitHub
// tokens, stays with the daemon (spec section 11).
var (
	baseEnv      = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "TMPDIR", "TERM", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}
	passPrefixes = []string{"ANTHROPIC_", "CLAUDE_CODE_"}
)

func passed(key string) bool {
	if slices.Contains(baseEnv, key) {
		return true
	}
	for _, p := range passPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// environment is what the agent gets: the passed part of the daemon's
// environment, the run's own variables, and a PATH that starts with the
// directory of the daemon's binary, so that `istari` is the daemon's own
// even when that directory is not on the daemon's PATH.
func environment(spec harness.RunSpec) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if _, own := spec.Env[k]; passed(k) && !own && k != "PATH" {
			env = append(env, kv)
		}
	}
	if _, own := spec.Env["PATH"]; !own {
		env = append(env, "PATH="+agentPath())
	}
	keys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+spec.Env[k])
	}
	return env
}

// agentPath is the daemon's PATH with the directory of the running binary
// first. Symlinks are not resolved: the directory a link named istari lies
// in holds an istari, the directory of its target may not.
func agentPath() string {
	path := os.Getenv("PATH")
	self, err := os.Executable()
	if err != nil {
		return path
	}
	dir := filepath.Dir(self)
	if path == "" {
		return dir
	}
	return dir + string(os.PathListSeparator) + path
}

func (h *Harness) start(ctx context.Context, spec harness.RunSpec, resume string) (harness.Session, error) {
	// The output goes to a pipe of our own, not one exec manages, so that
	// waiting for the process never depends on reading its output.
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(h.binary, args(spec, resume)...)
	cmd.Dir = spec.Workdir
	cmd.Env = environment(spec)
	cmd.Stdout = w
	// A process group of its own, so that Stop reaches the shells and tools
	// the agent started too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		r.Close() //nolint:errcheck // the start's error is the one returned
		w.Close() //nolint:errcheck // the start's error is the one returned
		return nil, fmt.Errorf("claudecode: start %s: %w", h.binary, err)
	}
	w.Close() //nolint:errcheck // the child holds its own copy of the write end; ours is closed only so that reads end when the child exits
	s := &session{
		cmd: cmd, out: r, queue: newQueue(),
		exited: make(chan struct{}), read: make(chan struct{}), done: make(chan struct{}),
		seen: map[string]bool{}, clock: h.clock,
	}
	go s.readOutput()
	go s.wait()
	go func() {
		select {
		case <-ctx.Done():
			if err := s.Stop(10 * time.Second); err != nil {
				log.Printf("istari: claudecode: stopping a canceled session: %v", err)
			}
		case <-s.done:
		}
	}()
	return s, nil
}

type session struct {
	cmd    *exec.Cmd
	out    *os.File
	queue  *queue
	exited chan struct{} // the process has exited
	read   chan struct{} // the output has been read to its end
	done   chan struct{} // both; the result is final
	clock  func() time.Time

	mu       sync.Mutex
	id       string
	seen     map[string]bool // message ids whose usage is counted
	summed   harness.Usage   // per-message sum
	final    *harness.Usage  // the result line's totals, if any
	failed   bool
	reason   string
	waitErr  error
	readErr  error
	result   harness.Result
	finalErr error
}

func (s *session) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id
}

func (s *session) Events() <-chan harness.Event { return s.queue.out }

func (s *session) Send(string) error { return harness.ErrSendNotSupported }

// Stop sends SIGTERM to the process group and SIGKILL after grace. It does
// nothing once the process has exited: its group id may belong to another
// process by then.
func (s *session) Stop(grace time.Duration) error {
	select {
	case <-s.exited:
		return nil
	default:
	}
	pgid := -s.cmd.Process.Pid
	if err := syscall.Kill(pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	select {
	case <-s.exited:
		return nil
	case <-time.After(grace):
	}
	if err := syscall.Kill(pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	<-s.exited
	return nil
}

func (s *session) Wait() (harness.Result, error) {
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result, s.finalErr
}

// wait reaps the process, gives the output readGrace to end, closes it if a
// background process still holds it, and then fixes the result.
func (s *session) wait() {
	err := s.cmd.Wait()
	s.mu.Lock()
	s.waitErr = err
	s.mu.Unlock()
	close(s.exited)
	select {
	case <-s.read:
	case <-time.After(readGrace):
		s.out.Close() //nolint:errcheck // closed only to end readOutput, which reports how the output ended
		<-s.read
	}
	s.finish()
}

func (s *session) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.result.SessionID = s.id
	s.result.Usage = s.summed
	if s.final != nil {
		s.result.Usage = *s.final
	}
	s.result.Failed, s.result.Reason = s.failed, s.reason
	s.result.BudgetSpent = s.reason == budgetSpent
	var exit *exec.ExitError
	switch {
	case s.waitErr == nil:
		s.result.ExitCode = 0
	case errors.As(s.waitErr, &exit):
		s.result.ExitCode = exit.ExitCode() // -1 when killed by a signal
	default:
		s.finalErr = s.waitErr
	}
	if s.finalErr == nil && s.readErr != nil && !errors.Is(s.readErr, os.ErrClosed) {
		s.finalErr = fmt.Errorf("claudecode: reading the stream: %w", s.readErr)
	}
	close(s.done)
}

// streamLine is one line of stream-json output.
type streamLine struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	IsError   bool   `json:"is_error"`
	SessionID string `json:"session_id"`
	Message   struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Usage *apiUsage `json:"usage"`
	} `json:"message"`
	Usage        *apiUsage `json:"usage"`
	TotalCostUSD float64   `json:"total_cost_usd"`
}

type apiUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

func (u apiUsage) usage() harness.Usage {
	return harness.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheReadTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheCreationInputTokens}
}

// readOutput turns the output into events. A message whose content spans
// several lines repeats its usage on each; it is counted once, by message id
// (a message without an id counts every time). The result line's totals win
// over the sum. Events never wait for a reader: they queue.
func (s *session) readOutput() {
	defer close(s.read)
	defer s.queue.close()
	sc := bufio.NewScanner(s.out)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		var line streamLine
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			continue // not a stream line, e.g. a warning
		}
		s.mu.Lock()
		if line.SessionID != "" {
			s.id = line.SessionID
		}
		s.mu.Unlock()
		switch line.Type {
		case "assistant":
			for _, c := range line.Message.Content {
				switch c.Type {
				case "text":
					s.queue.push(harness.Event{Kind: harness.EventMessage, Text: c.Text})
					if reset, ok := usageLimit(c.Text, s.clock()); ok {
						s.queue.push(harness.Event{Kind: harness.EventUsageLimit, Text: c.Text, Reset: reset})
					}
				case "tool_use":
					s.queue.push(harness.Event{Kind: harness.EventToolCall, Tool: c.Name, ToolInput: c.Input})
				}
			}
			if u := line.Message.Usage; u != nil {
				usage := u.usage()
				usage.CostUSD = estimate(line.Message.Model, usage)
				s.mu.Lock()
				first := line.Message.ID == "" || !s.seen[line.Message.ID]
				s.seen[line.Message.ID] = true
				if first {
					s.summed = s.summed.Add(usage)
				}
				s.mu.Unlock()
				if first {
					s.queue.push(harness.Event{Kind: harness.EventUsage, Usage: usage})
				}
			}
		case "result":
			s.mu.Lock()
			s.failed, s.reason = line.IsError, line.Subtype
			if line.Usage != nil {
				total := line.Usage.usage()
				total.CostUSD = line.TotalCostUSD
				s.final = &total
			}
			s.mu.Unlock()
		}
	}
	if err := sc.Err(); err != nil {
		s.mu.Lock()
		s.readErr = err
		s.mu.Unlock()
		io.Copy(io.Discard, s.out) //nolint:errcheck // only keeps the harness from blocking on a full pipe; readErr already holds the failure
	}
}

// queue hands events to a reader in order without ever blocking the writer.
type queue struct {
	in  chan harness.Event
	out chan harness.Event
}

func newQueue() *queue {
	q := &queue{in: make(chan harness.Event), out: make(chan harness.Event)}
	go q.run()
	return q
}

func (q *queue) push(e harness.Event) { q.in <- e }
func (q *queue) close()               { close(q.in) }

func (q *queue) run() {
	defer close(q.out)
	var pending []harness.Event
	in := q.in
	for in != nil || len(pending) > 0 {
		var out chan harness.Event
		var next harness.Event
		if len(pending) > 0 {
			out, next = q.out, pending[0]
		}
		select {
		case e, ok := <-in:
			if !ok {
				in = nil
				continue
			}
			pending = append(pending, e)
		case out <- next:
			pending = pending[1:]
		}
	}
}
