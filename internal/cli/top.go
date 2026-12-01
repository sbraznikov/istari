package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-isatty"
	"github.com/muesli/termenv"
	"github.com/spf13/cobra"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tui"
)

// frameWidth is the width of the one frame that istari top prints without
// a terminal: the width of the mockups in docs/tui.
const frameWidth = 160

func newTopCommand(opts *Options) *cobra.Command {
	var theme string
	cmd := &cobra.Command{
		Use:   "top",
		Short: "monitor the daemon in the terminal (spec section 10)",
		Long:  "istari top shows the agents, tickets, events and decisions of the daemon.\nWithout a terminal it prints one frame and exits.",
		Args:  Args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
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
			projects, err := topStatus(cmd, opts, cfg)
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
			}
			f, ok := out.(*os.File)
			if !ok || !isatty.IsTerminal(f.Fd()) {
				o.Width, o.Height = frameWidth, 3
				_, err := fmt.Fprintln(out, tui.New(o).View())
				return err
			}
			c, err := newClient(opts)
			if err != nil {
				return err
			}
			o.Events = func(after store.Cursor) ([]store.Event, error) {
				return c.events(cmd.Context(), after, store.Filter{})
			}
			// OSC 52: the terminal puts the text on its clipboard, also
			// over SSH. A terminal without OSC 52 ignores it.
			o.Copy = func(text string) error {
				termenv.NewOutput(f).Copy(text)
				return nil
			}
			_, err = tea.NewProgram(tui.New(o), tea.WithAltScreen(), tea.WithOutput(f), tea.WithContext(cmd.Context())).Run()
			return err
		},
	}
	cmd.Flags().StringVar(&theme, "theme", "", "theme of this session (default [tui] theme of the config)")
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

// topStatus is the header status of each project of the config, from the
// tickets and runs of the daemon. The spend is the installation's: the
// daily budget caps all runs of the installation (spec section 7.5).
func topStatus(cmd *cobra.Command, opts *Options, cfg *config.Config) ([]tui.Status, error) {
	var tickets []api.TicketView
	if err := opts.call(cmd, "ticket.list", "", api.Empty{}, &tickets); err != nil {
		return nil, err
	}
	var runs []runner.Run
	if err := opts.call(cmd, "run.list", "", api.Empty{}, &runs); err != nil {
		return nil, err
	}
	var daily api.DailyBudget
	if err := opts.call(cmd, "budget.daily", "", api.Empty{}, &daily); err != nil {
		return nil, err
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
		// The Decisions number is the sum of the items that wait for a
		// human (spec section 10.4): the pull requests that wait for an
		// approval and the holds that a human lifts. The daemon has no
		// decision cards yet.
		for _, tk := range tickets {
			if tk.Project != p.Name || tk.State.Finished() {
				continue
			}
			if tk.Hold != "" {
				st.OnHold++
			}
			if core.HumanHold(tk.Hold) {
				st.Waiting++
			}
			if tk.State == core.TicketAwaitingApproval {
				st.Waiting++
			}
		}
		out = append(out, st)
	}
	return out, nil
}
