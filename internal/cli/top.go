package cli

import (
	"context"
	"fmt"
	"io"
	"os"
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
	frameHeight = 31
)

func newTopCommand(opts *Options) *cobra.Command {
	var theme string
	cmd := &cobra.Command{
		Use:   "top",
		Short: "monitor the daemon in the terminal (spec section 10)",
		Long:  "istari top shows the agents, tickets, events and decisions of the daemon.\nWithout a terminal it prints one frame and exits.",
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
			_, err = tea.NewProgram(m, tea.WithAltScreen(), tea.WithOutput(f), tea.WithContext(cmd.Context())).Run()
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
	// The flag wins over [tui] theme (spec section 10.6).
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
	projects, err := topStatus(ctx, c, cfg, time.Now())
	if err != nil {
		return tui.Model{}, err
	}
	return tui.New(tui.Options{
		Theme:     th,
		Profile:   colorProfile(out),
		Projects:  projects,
		Themes:    loadableThemes(dir),
		SaveTheme: func(name string) error { return config.SetTUITheme(path, name) },
		Events: func(after store.Cursor) ([]store.Event, error) {
			return c.events(ctx, after, store.Filter{})
		},
		// OSC 52: the terminal puts the text on its clipboard, also over
		// SSH. A terminal without OSC 52 ignores it.
		Copy: func(text string) error {
			termenv.NewOutput(out).Copy(text)
			return nil
		},
	}), nil
}

// colorProfile is the color support of the environment: none with NO_COLOR
// (spec section 10.6), else what COLORTERM and TERM give.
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
		round: map[string]int{}, refining: map[string]bool{}}
	for _, tk := range tickets {
		rows.byRef[tk.Ref] = tk
	}
	for _, r := range runs {
		rows.spent[r.Ticket] += r.Usage.CostUSD
	}
	for _, task := range tasks {
		rows.round[task.Ticket] = max(rows.round[task.Ticket], pipeline.RoundOf(task))
		if task.Role == "refiner" && !finished(task.State) {
			rows.refining[task.Ticket] = true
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
			if tk.Project == p.Name && tk.Hold != "" && tk.State != core.TicketDone && tk.State != core.TicketCanceled {
				st.OnHold++
			}
		}
		// The holds are the part of the Decisions items that the daemon
		// knows today (spec section 10.4).
		st.Waiting = st.OnHold
		if err := rows.fill(&st, tickets); err != nil {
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
	round    map[string]int     // the latest round of the tasks, by ticket
	refining map[string]bool    // the tickets with an open refiner task
}

// fill gives st the open tickets of its project, with the open children of
// those tickets from other projects, and the number done today.
func (tr topRows) fill(st *tui.Status, tickets []api.TicketView) error {
	var refs []string
	for _, tk := range tickets {
		if tk.Project != st.Project {
			continue
		}
		if open(tk.Ticket) {
			refs = append(refs, tk.Ref)
		} else if tk.State == core.TicketDone && sameDay(tk.Updated, tr.now) {
			st.DoneToday++
		}
	}
	// A child of another project shows under its parent (spec section
	// 10.2); refs grows while it is read, so children of children come too.
	for i := 0; i < len(refs); i++ {
		for _, c := range tr.byRef[refs[i]].Children {
			if child, ok := tr.byRef[c]; ok && open(child.Ticket) && !slices.Contains(refs, c) {
				refs = append(refs, c)
			}
		}
	}
	for _, ref := range refs {
		row, err := tr.row(tr.byRef[ref].Ticket)
		if err != nil {
			return err
		}
		st.Tickets = append(st.Tickets, row)
	}
	return nil
}

// row is the row of one ticket, with its journal from ticket.journal.
func (tr topRows) row(tk core.Ticket) (tui.TicketRow, error) {
	var j api.TicketJournal
	if err := tr.c.call(tr.ctx, "ticket.journal", "", api.TicketShowRequest{Ref: tk.Ref}, &j); err != nil {
		return tui.TicketRow{}, err
	}
	// The age in state runs from the last transition to the state; a ticket
	// without one in its journal counts from its last change.
	since := tk.Updated
	for _, e := range j.Entries {
		if e.Kind == journal.Transition && e.Transition != nil && e.Transition.To == string(tk.State) {
			since = e.At
		}
	}
	return tui.TicketRow{
		Ref: tk.Ref, Title: tk.Title, Priority: tk.Priority, Size: tk.Size, State: string(tk.State), Hold: tk.Hold,
		Round: tr.round[tk.Ref], Rounds: tr.cfg.Defaults.MaxReviewRounds + tk.GrantedRounds, Refining: tr.refining[tk.Ref],
		Age: tr.now.Sub(since), Spent: tr.spent[tk.Ref], Budget: tr.cfg.Defaults.BudgetUSD[tk.Size],
		Needs: tk.Needs, Children: tk.Children, Journal: j.Entries, WorkState: j.WorkState,
	}, nil
}

// open reports whether a ticket is not finished.
func open(tk core.Ticket) bool {
	return tk.State != core.TicketDone && tk.State != core.TicketCanceled
}

// finished reports whether a task is in an end state.
func finished(s core.TaskState) bool {
	return s == core.TaskCompleted || s == core.TaskFailed || s == core.TaskCanceled
}

// sameDay reports whether a and b are on the same day in UTC.
func sameDay(a, b time.Time) bool {
	return a.UTC().Format(time.DateOnly) == b.UTC().Format(time.DateOnly)
}
