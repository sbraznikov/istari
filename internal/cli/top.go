package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-isatty"
	"github.com/muesli/termenv"
	"github.com/spf13/cobra"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tui"
)

// frameWidth and frameHeight are the size of the one frame that istari top
// prints without a terminal: the size of the mockups in docs/tui.
const (
	frameWidth  = 160
	frameHeight = 36
)

func newTopCommand(opts *Options) *cobra.Command {
	var theme string
	cmd := &cobra.Command{
		Use:   "top",
		Short: "monitor the daemon in the terminal (spec section 10)",
		Long:  "istari top shows one ticket board for the selected project.\nUse Enter or click to open ticket detail; Escape returns to the board.\nUse f for filters, n for Needs You, s for sort, P for project and ? for help.\nWithout a terminal it prints one frame and exits.",
		Args:  Args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			out := cmd.OutOrStdout()
			m, err := TopModel(cmd.Context(), opts, theme, out)
			if err != nil {
				return err
			}
			f, ok := out.(*os.File)
			if !ok || !isatty.IsTerminal(f.Fd()) {
				next, _ := m.Update(tea.WindowSizeMsg{Width: frameWidth, Height: frameHeight})
				_, err := fmt.Fprintln(out, next.View())
				return err
			}
			_, err = tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithOutput(f), tea.WithContext(cmd.Context())).Run()
			return err
		},
	}
	cmd.Flags().StringVar(&theme, "theme", "", "theme of this session (default [tui] theme of the config)")
	return cmd
}

// TopModel is the TUI of istari top with the data of the daemon for the
// config of opts. It uses the theme named theme ("": [tui] theme of the
// config) and the colors that out supports.
func TopModel(ctx context.Context, opts *Options, theme string, out io.Writer) (tui.Model, error) {
	return topModel(ctx, opts, theme, out, time.Now)
}

func topModel(ctx context.Context, opts *Options, theme string, out io.Writer, clock func() time.Time) (tui.Model, error) {
	cfg, err := loadConfig(opts.Config)
	if err != nil {
		return tui.Model{}, err
	}
	path, err := configPath(opts)
	if err != nil {
		return tui.Model{}, err
	}
	dir, err := themeDir(opts)
	if err != nil {
		return tui.Model{}, err
	}
	// The flag wins over [tui] theme (spec section 10.5).
	if theme == "" {
		theme = cfg.TUI.Theme
	}
	th, err := tui.LoadTheme(dir, theme)
	if err != nil {
		return tui.Model{}, err
	}
	c, err := newClient(opts)
	if err != nil {
		return tui.Model{}, err
	}
	projects, err := topStatus(ctx, c, cfg, clock())
	if err != nil {
		return tui.Model{}, err
	}
	feed := newAgentsFeed(c, cfg)
	agents, err := feed.poll(ctx)
	if err != nil {
		return tui.Model{}, err
	}
	// The actor is looked up at the first decision: the screens open
	// without a tracker login.
	dc := decider{c: c, actor: func(ctx context.Context) (string, error) { return opts.actorOf(ctx, opts.Actor != "") }}
	return tui.New(tui.Options{
		Clock:     clock,
		Theme:     th,
		Profile:   colorProfile(out),
		Projects:  projects,
		Themes:    loadableThemes(dir),
		SaveTheme: func(name string) error { return config.SetTUITheme(path, name) },
		Agents:    agents,
		Poll: func() (tui.PollData, error) {
			// The next tick and this limit keep connection failures below
			// 10 seconds, also when the daemon cannot answer (spec section 10).
			pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			agents, err := feed.poll(pollCtx)
			if err != nil {
				return tui.PollData{}, err
			}
			projects, err := topStatus(pollCtx, c, cfg, clock())
			return tui.PollData{Agents: agents, Projects: projects}, err
		},
		Decide: func(d tui.Decision) ([]tui.Status, error) {
			if err := dc.decide(ctx, d); err != nil {
				return nil, err
			}
			statuses, err := topStatus(ctx, c, cfg, clock())
			if err != nil {
				return nil, fmt.Errorf("the decision is done, but the screen did not read the daemon again: %v", err)
			}
			return statuses, nil
		},
		OpenURL: func(url string) error { return openURL(ctx, url) },
		RunLog:  func(run string) ([]string, error) { return runLog(ctx, c, run) },
		TicketContent: func(ref string) (string, error) {
			var content api.TicketContent
			if err := c.call(ctx, "ticket.content", "", api.TicketShowRequest{Ref: ref}, &content); err != nil {
				return "", err
			}
			return content.Body, nil
		},
	}), nil
}

// runLog is the full log of the run, a line per transcript line as istari
// run logs prints it.
func runLog(ctx context.Context, c *client, run string) ([]string, error) {
	var out []string
	var after runner.TranscriptPos
	for {
		var page api.RunLogs
		if err := c.call(ctx, "run.logs", "", api.RunLogsRequest{ID: run, After: after}, &page); err != nil {
			return nil, err
		}
		if !page.Removed.IsZero() {
			return nil, fmt.Errorf("run log: the retention pass removed the transcript of %s on %s", run, page.Removed.Format(time.DateOnly))
		}
		for _, line := range page.Lines {
			out = append(out, logLine(line, false))
		}
		if len(page.Lines) == 0 {
			return out, nil
		}
		after = page.Next
	}
}

// openURL opens url in the browser of the system: open on macOS,
// xdg-open elsewhere.
func openURL(ctx context.Context, url string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	if out, err := exec.CommandContext(ctx, opener, url).CombinedOutput(); err != nil {
		return fmt.Errorf("open %s: %v: %s", url, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// colorProfile is the color support of the environment: none with NO_COLOR
// (spec section 10.5), else what COLORTERM and TERM give.
func colorProfile(w io.Writer) tui.Profile {
	if os.Getenv("NO_COLOR") != "" {
		return tui.ProfileNoColor
	}
	// WithUnsafe: a frame printed without a terminal keeps its colors.
	switch termenv.NewOutput(w, termenv.WithUnsafe()).EnvColorProfile() {
	case termenv.TrueColor:
		return tui.ProfileTrueColor
	case termenv.ANSI256:
		return tui.Profile256
	case termenv.ANSI:
		return tui.Profile16
	}
	return tui.ProfileNoColor
}

// loadableThemes are the themes the T key goes through: the built-in ones,
// then the custom ones that load.
func loadableThemes(dir string) []tui.Theme {
	// A custom theme that does not load is left out here: istari theme
	// list marks it, and istari theme check says why. When dir cannot be
	// searched, the list has the built-in themes and T goes through them.
	list, _ := tui.ListThemes(dir)
	var out []tui.Theme
	for _, l := range list {
		if l.Err == nil {
			out = append(out, l.Theme)
		}
	}
	return out
}

// agentsFeed reads the Agents screen and keeps its checkpoint event cursor.
type agentsFeed struct {
	c     *client
	cfg   *config.Config
	after store.Cursor
	// checkpoints are the checkpoints of each ticket, the last one last.
	checkpoints map[string][]checkpointEvent
	operations  map[string]string
}

// checkpointEvent is a journal.checkpoint event.
type checkpointEvent struct {
	At         time.Time                `json:"at"`
	Checkpoint *journal.CheckpointEntry `json:"checkpoint"`
}

func newAgentsFeed(c *client, cfg *config.Config) *agentsFeed {
	return &agentsFeed{
		c: c, cfg: cfg, checkpoints: map[string][]checkpointEvent{}, operations: map[string]string{},
	}
}

// poll reads runs, tasks, tickets and new checkpoint events.
func (f *agentsFeed) poll(ctx context.Context) (tui.AgentsData, error) {
	var runs []runner.Run
	if err := f.c.call(ctx, "run.list", "", api.Empty{}, &runs); err != nil {
		return tui.AgentsData{}, err
	}
	var tasks []core.Task
	if err := f.c.call(ctx, "task.list", "", api.Empty{}, &tasks); err != nil {
		return tui.AgentsData{}, err
	}
	var tickets []api.TicketView
	if err := f.c.call(ctx, "ticket.list", "", api.Empty{}, &tickets); err != nil {
		return tui.AgentsData{}, err
	}
	taskOf := map[string]core.Task{}
	for _, tk := range tasks {
		taskOf[tk.ID] = tk
	}
	ticketOf := map[string]api.TicketView{}
	for _, tk := range tickets {
		ticketOf[tk.Ref] = tk
	}
	spent := map[string]float64{}
	var running []runner.Run
	for _, r := range runs {
		spent[r.Ticket] += r.Usage.CostUSD
		if r.State == runner.RunRunning {
			running = append(running, r)
		}
	}
	slices.SortFunc(running, func(a, b runner.Run) int { return strings.Compare(a.Profile, b.Profile) })
	if err := f.readCheckpoints(ctx); err != nil {
		return tui.AgentsData{}, err
	}

	var data tui.AgentsData
	busy := map[string]bool{}
	for _, r := range running {
		busy[r.Profile] = true
		data.Slots = append(data.Slots, tui.Slot{Profile: r.Profile, Run: f.slotRun(r, taskOf[r.Task], ticketOf, spent)})
	}
	for _, p := range f.profiles() {
		if !busy[p] {
			data.Slots = append(data.Slots, tui.Slot{Profile: p})
		}
	}
	return data, nil
}

// slotRun is the card and the ticket of a running run.
func (f *agentsFeed) slotRun(r runner.Run, task core.Task, ticketOf map[string]api.TicketView, spent map[string]float64) *tui.SlotRun {
	tk := ticketOf[r.Ticket]
	sr := &tui.SlotRun{
		ID: r.ID, Ticket: shortRef(r.Ticket), Ref: r.Ticket, Hold: tk.Hold, URL: tk.URL,
		Stage: stageOf(task), Started: r.Started,
		Lease: core.DefaultLease, LeaseUntil: task.LeaseUntil,
	}
	cps := f.checkpoints[r.Ticket]
	for _, cp := range cps {
		sr.PR = cmp.Or(cp.Checkpoint.PR, sr.PR)
	}
	switch r.Role {
	case "reviewer":
		if round := pipeline.RoundOf(task); round > 0 {
			// The limit of the default pipeline settings: the client does
			// not read the pipeline.toml of the repository.
			sr.Detail = fmt.Sprintf("round %d of %d", round, f.cfg.Defaults.MaxReviewRounds+tk.GrantedRounds)
		}
	}
	card := tui.TicketCard{
		Title: tk.Title, State: string(tk.State), Priority: cmp.Or(tk.Priority, core.DefaultPriority), Size: cmp.Or(tk.Size, "—"),
		// Attempts counts the failed attempts: the run is the next one.
		Attempt: task.Attempts + 1, MaxAttempts: task.MaxAttempts, Branch: "—",
		RunSpend: r.Usage.CostUSD, TicketSpend: spent[r.Ticket], TicketBudget: f.cfg.Defaults.BudgetUSD[cmp.Or(tk.Size, "M")],
	}
	for _, n := range tk.Needs {
		card.Needs = append(card.Needs, tui.Need{Ticket: shortRef(n), State: string(ticketOf[n].State)})
	}
	if len(cps) > 0 {
		last := cps[len(cps)-1]
		card.Checkpoint = &tui.Checkpoint{At: last.At, Summary: last.Checkpoint.Done}
		card.Branch = cmp.Or(last.Checkpoint.Branch, card.Branch)
	}
	sr.Card = card
	if operation := f.operations[r.ID]; operation != "" {
		sr.Detail = operation
	}
	return sr
}

// readCheckpoints reads new checkpoint events for the ticket cards.
func (f *agentsFeed) readCheckpoints(ctx context.Context) error {
	for {
		page, err := f.c.events(ctx, f.after, store.Filter{})
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		f.after = page[len(page)-1].Cursor
		for _, e := range page {
			if e.Type == runner.EventCheckStarted || e.Type == runner.EventCheckEnded {
				var check runner.CheckEvent
				if json.Unmarshal(e.Payload, &check) == nil {
					if e.Type == runner.EventCheckStarted {
						f.operations[e.Run] = check.Moment + ": " + check.Check + " running"
					} else {
						delete(f.operations, e.Run)
					}
				}
				continue
			}
			if e.Type != journal.EventPrefix+string(journal.Checkpoint) {
				continue
			}
			var cp checkpointEvent
			if json.Unmarshal(e.Payload, &cp) != nil || cp.Checkpoint == nil {
				continue
			}
			f.checkpoints[e.Ticket] = append(f.checkpoints[e.Ticket], cp)
		}
	}
}

// profiles are the slots of the config: role-1, role-2… for each role of
// the pipeline and of [roles], as the runner makes them (runner.SlotsOf),
// in the order of the roles. The daemon leaves out the slots whose harness
// cannot run on its machine; this list has them.
func (f *agentsFeed) profiles() []string {
	roles := slices.Concat(pipeline.AgentRoles, slices.Collect(maps.Keys(f.cfg.Roles)))
	slices.Sort(roles)
	var out []string
	for _, role := range slices.Compact(roles) {
		for i := 1; i <= max(f.cfg.Defaults.MaxConcurrentRunsByRole[role], 1); i++ {
			out = append(out, fmt.Sprintf("%s-%d", role, i))
		}
	}
	return out
}

// stageOf is the pipeline stage of a task; the role for a task that the
// engine did not make.
func stageOf(task core.Task) string { return cmp.Or(pipeline.StageOf(task), task.Role) }

// shortRef is a ticket ref as the screens show it: the repository name
// and the number, "service#211" for gh:acme/service#211.
func shortRef(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// topStatus is the header status and the open tickets of each project of
// the config, from the tickets, runs and tasks of the daemon at now. The
// spend is the installation's: the daily budget caps all runs of the
// installation (spec section 7.5).
func topStatus(ctx context.Context, c *client, cfg *config.Config, now time.Time) ([]tui.Status, error) {
	var tickets []api.TicketView
	if err := c.call(ctx, "ticket.list", "", api.Empty{}, &tickets); err != nil {
		return nil, err
	}
	var runs []runner.Run
	if err := c.call(ctx, "run.list", "", api.Empty{}, &runs); err != nil {
		return nil, err
	}
	var daily api.DailyBudget
	if err := c.call(ctx, "budget.daily", "", api.Empty{}, &daily); err != nil {
		return nil, err
	}
	var tasks []core.Task
	if err := c.call(ctx, "task.list", "", api.Empty{}, &tasks); err != nil {
		return nil, err
	}
	rows := topRows{ctx: ctx, c: c, cfg: cfg, now: now, byRef: map[string]api.TicketView{}, spent: map[string]float64{},
		round: map[string]int{}, refining: map[string]bool{}, approve: map[string]string{}, journals: map[string]api.TicketJournal{}}
	for _, tk := range tickets {
		rows.byRef[tk.Ref] = tk
	}
	for _, r := range runs {
		rows.spent[r.Ticket] += r.Usage.CostUSD
	}
	rows.runs = runs
	for _, task := range tasks {
		rows.round[task.Ticket] = max(rows.round[task.Ticket], pipeline.RoundOf(task))
		if task.Role == "refiner" && !finished(task.State) {
			rows.refining[task.Ticket] = true
		}
		if pipeline.StageOf(task) == "approve" && task.State == core.TaskReady {
			rows.approve[task.Ticket] = task.ID
		}
	}
	var out []tui.Status
	for _, p := range cfg.Projects {
		st := tui.Status{Project: p.Name, Spend: &tui.Spend{Spent: daily.SpentUSD, Budget: daily.BudgetUSD}}
		for _, r := range p.RepoList() {
			_, name, _ := strings.Cut(r.Repo, "/")
			st.Repos = append(st.Repos, name)
		}
		for _, r := range runs {
			if r.Project == p.Name && r.State == runner.RunRunning {
				st.Running++
			}
		}
		for _, tk := range tickets {
			if tk.Project == p.Name && !tk.State.Finished() && tk.Hold != "" {
				st.OnHold++
			}
		}
		if err := rows.fill(&st, tickets); err != nil {
			return nil, err
		}
		// The daemon has no decision cards yet (#39).
		if err := rows.waiting(&st, tickets); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// topRows makes the rows of the Tickets screen (spec section 10.2) from
// what the daemon gave.
type topRows struct {
	ctx      context.Context
	c        *client
	cfg      *config.Config
	now      time.Time
	byRef    map[string]api.TicketView
	spent    map[string]float64 // spend of the runs, by ticket
	runs     []runner.Run
	round    map[string]int    // the latest round of the tasks, by ticket
	refining map[string]bool   // the tickets with an open refiner task
	approve  map[string]string // the ready approve task, by ticket
	// journals are the journals read so far, by ticket: the Tickets and
	// the Decisions screens read each journal once.
	journals map[string]api.TicketJournal
}

// journal is the journal of the ticket ref, from ticket.journal.
func (tr topRows) journal(ref string) (api.TicketJournal, error) {
	if j, ok := tr.journals[ref]; ok {
		return j, nil
	}
	var j api.TicketJournal
	if err := tr.c.call(tr.ctx, "ticket.journal", "", api.TicketShowRequest{Ref: ref}, &j); err != nil {
		return api.TicketJournal{}, err
	}
	tr.journals[ref] = j
	return j, nil
}

// fill gives st the open tickets of its project, with the open children of
// those tickets from other projects, and the number done today.
func (tr topRows) fill(st *tui.Status, tickets []api.TicketView) error {
	var refs []string
	for _, tk := range tickets {
		if tk.Project != st.Project {
			continue
		}
		refs = append(refs, tk.Ref)
	}
	for _, ref := range refs {
		row, err := tr.row(tr.byRef[ref].Ticket)
		if err != nil {
			return err
		}
		st.Tickets = append(st.Tickets, row)
		if row.State == string(core.TicketDone) && sameDay(row.Completed, tr.now) {
			st.DoneToday++
		}
	}
	return nil
}

// row is the row of one ticket, with its journal from ticket.journal.
func (tr topRows) row(tk core.Ticket) (tui.TicketRow, error) {
	j, err := tr.journal(tk.Ref)
	if err != nil {
		return tui.TicketRow{}, err
	}
	completedChildren := 0
	for _, ref := range tk.Children {
		if tr.byRef[ref].State == core.TicketDone {
			completedChildren++
		}
	}
	completed := time.Time{}
	if tk.State == core.TicketDone {
		completed = inStateSince(tk, j.Entries)
	}
	var history []tui.TicketRun
	activity := tk.Updated
	for _, entry := range j.Entries {
		if entry.At.After(activity) {
			activity = entry.At
		}
	}
	for _, run := range tr.runs {
		if run.Ticket == tk.Ref {
			if run.Started.After(activity) {
				activity = run.Started
			}
			if run.Ended.After(activity) {
				activity = run.Ended
			}
			history = append(history, tui.TicketRun{ID: run.ID, Profile: run.Profile, State: run.State, Started: run.Started, Ended: run.Ended, Cost: run.Usage.CostUSD, InputTokens: run.Usage.InputTokens, OutputTokens: run.Usage.OutputTokens})
		}
	}
	return tui.TicketRow{
		Runs: history,
		Ref:  tk.Ref, Title: tk.Title, URL: tk.URL, Priority: tk.Priority, Size: tk.Size, State: string(tk.State), Hold: tk.Hold,
		Round: tr.round[tk.Ref], Rounds: tr.cfg.Defaults.MaxReviewRounds + tk.GrantedRounds, Refining: tr.refining[tk.Ref],
		Age: tr.now.Sub(inStateSince(tk, j.Entries)), Spent: tr.spent[tk.Ref], Budget: tr.cfg.Defaults.BudgetUSD[tk.Size],
		Needs: tk.Needs, Soft: tk.Soft, Children: tk.Children, Journal: j.Entries, WorkState: j.WorkState,
		CompletedChildren: completedChildren, Updated: activity, Completed: completed,
		Waiting:      tr.byRef[tk.Ref].Waiting,
		DeliveryMode: tk.Delivery.Mode, TargetBranch: tk.Delivery.TargetBranch,
	}, nil
}

// inStateSince is when tk came into its state: the last transition to the
// state in its journal; a ticket without one counts from its last change.
func inStateSince(tk core.Ticket, entries []journal.Entry) time.Time {
	since := tk.Updated
	for _, e := range entries {
		if e.Kind == journal.Transition && e.Transition != nil && e.Transition.To == string(tk.State) {
			since = e.At
		}
	}
	return since
}

// finished reports whether a task is in an end state.
func finished(s core.TaskState) bool {
	return s == core.TaskCompleted || s == core.TaskFailed || s == core.TaskCanceled
}

// sameDay reports whether a and b are on the same day in UTC.
func sameDay(a, b time.Time) bool {
	return a.UTC().Format(time.DateOnly) == b.UTC().Format(time.DateOnly)
}
