package cli

import (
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
	var tab int
	cmd := &cobra.Command{
		Use:   "top",
		Short: "monitor the daemon in the terminal (spec section 10)",
		Long:  "istari top shows the agents, tickets, events and decisions of the daemon.\nWithout a terminal it prints one frame and exits.",
		Args:  Args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if tab < 1 || tab > 4 {
				return usageError{fmt.Errorf("--tab %d: give a screen from 1 to 4", tab)}
			}
			cfg, err := loadConfig(opts.Config)
			if err != nil {
				return err
			}
			path, err := configPath(opts)
			if err != nil {
				return err
			}
			dir, err := themeDir(opts)
			if err != nil {
				return err
			}
			// The flag wins over [tui] theme (spec section 10.6).
			if theme == "" {
				theme = cfg.TUI.Theme
			}
			th, err := tui.LoadTheme(dir, theme)
			if err != nil {
				return err
			}
			projects, err := topStatus(cmd, opts, cfg, time.Now())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			o := tui.Options{
				Theme:     th,
				Profile:   colorProfile(out),
				Projects:  projects,
				Themes:    loadableThemes(dir),
				SaveTheme: func(name string) error { return config.SetTUITheme(path, name) },
				Tab:       tab - 1,
			}
			f, ok := out.(*os.File)
			if !ok || !isatty.IsTerminal(f.Fd()) {
				o.Width, o.Height = frameWidth, frameHeight
				_, err := fmt.Fprintln(out, tui.New(o).View())
				return err
			}
			_, err = tea.NewProgram(tui.New(o), tea.WithAltScreen(), tea.WithOutput(f), tea.WithContext(cmd.Context())).Run()
			return err
		},
	}
	cmd.Flags().StringVar(&theme, "theme", "", "theme of this session (default [tui] theme of the config)")
	cmd.Flags().IntVar(&tab, "tab", 1, "screen at the start, 1-4 as its key")
	return cmd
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
// daemon has no daily spend yet, so the spend is unknown.
func topStatus(cmd *cobra.Command, opts *Options, cfg *config.Config, now time.Time) ([]tui.Status, error) {
	var tickets []api.TicketView
	if err := opts.call(cmd, "ticket.list", "", api.Empty{}, &tickets); err != nil {
		return nil, err
	}
	var runs []runner.Run
	if err := opts.call(cmd, "run.list", "", api.Empty{}, &runs); err != nil {
		return nil, err
	}
	var tasks []core.Task
	if err := opts.call(cmd, "task.list", "", api.Empty{}, &tasks); err != nil {
		return nil, err
	}
	rows := topRows{cmd: cmd, opts: opts, cfg: cfg, now: now, byRef: map[string]api.TicketView{}, spent: map[string]float64{}, round: map[string]int{}}
	for _, tk := range tickets {
		rows.byRef[tk.Ref] = tk
	}
	for _, r := range runs {
		rows.spent[r.Ticket] += r.Usage.CostUSD
	}
	for _, task := range tasks {
		rows.round[task.Ticket] = max(rows.round[task.Ticket], pipeline.RoundOf(task))
	}
	var out []tui.Status
	for _, p := range cfg.Projects {
		st := tui.Status{Project: p.Name}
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
	cmd   *cobra.Command
	opts  *Options
	cfg   *config.Config
	now   time.Time
	byRef map[string]api.TicketView
	spent map[string]float64 // spend of the runs, by ticket
	round map[string]int     // the latest round of the tasks, by ticket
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
	if err := tr.opts.call(tr.cmd, "ticket.journal", "", api.TicketShowRequest{Ref: tk.Ref}, &j); err != nil {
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
		Round: tr.round[tk.Ref], Rounds: tr.cfg.Defaults.MaxReviewRounds + tk.GrantedRounds,
		Age: tr.now.Sub(since), Spent: tr.spent[tk.Ref], Budget: tr.cfg.Defaults.BudgetUSD[tk.Size],
		Needs: tk.Needs, Children: tk.Children, Journal: j.Entries, WorkState: j.WorkState,
	}, nil
}

// open reports whether a ticket is not finished.
func open(tk core.Ticket) bool {
	return tk.State != core.TicketDone && tk.State != core.TicketCanceled
}

// sameDay reports whether a and b are on the same day in UTC.
func sameDay(a, b time.Time) bool {
	return a.UTC().Format(time.DateOnly) == b.UTC().Format(time.DateOnly)
}
