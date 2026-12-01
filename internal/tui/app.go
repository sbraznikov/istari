package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// Status is what the header shows of a project (spec section 10).
type Status struct {
	Project string
	Repos   []string
	// Running is the number of runs in progress.
	Running int
	// OnHold is the number of tickets on hold.
	OnHold int
	// Waiting is the number of items waiting for a human: the number on
	// the Decisions tab.
	Waiting int
	// Spent is the spend of the day in dollars.
	Spent float64
	// Budget is the daily budget in dollars; 0: no daily budget, and no
	// meter.
	Budget float64
}

// Options configures the TUI.
type Options struct {
	// Theme is the theme at the start.
	Theme   Theme
	Profile Profile
	// Projects holds the status of each project; P cycles through them.
	Projects []Status
	// Width and Height are the size of the terminal; a window size
	// message changes them.
	Width, Height int
}

// Model is the Bubble Tea model of istari top.
type Model struct {
	opts    Options
	st      styles
	tab     int
	project int
}

// New returns the TUI on the first tab and the first project.
func New(o Options) Model {
	return Model{opts: o, st: newStyles(o.Theme, o.Profile)}
}

// Init starts nothing: the status comes with the options.
func (m Model) Init() tea.Cmd { return nil }

// Update handles a key or a window size message.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.opts.Width, m.opts.Height = msg.Width, msg.Height
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		}
	}
	return m, nil
}

// View draws the header, an empty body and the footer: the content of the
// screens is not part of the shell.
func (m Model) View() string {
	body := max(m.opts.Height-2, 1)
	out := make([]string, 0, body+2)
	out = append(out, m.header())
	for range body {
		out = append(out, m.st.space(m.opts.Width))
	}
	out = append(out, m.footer())
	return strings.Join(out, "\n")
}

// status is the status of the selected project.
func (m Model) status() Status {
	if len(m.opts.Projects) == 0 {
		return Status{}
	}
	return m.opts.Projects[m.project]
}
