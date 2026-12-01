package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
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
	// help reports whether the help with all keys is open.
	help bool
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
		switch k := msg.String(); k {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "1", "2", "3", "4":
			m.tab = int(k[0] - '1')
		case "P":
			if len(m.opts.Projects) > 0 {
				m.project = (m.project + 1) % len(m.opts.Projects)
			}
		case "?":
			m.help = true
		case "esc":
			m.help = false
		}
	}
	return m, nil
}

// View draws the header, the body and the footer. The body is empty or the
// help: the content of the screens is not part of the shell.
func (m Model) View() string {
	height := max(m.opts.Height-2, 1)
	var body []string
	if m.help {
		body = m.helpLines()
	}
	out := make([]string, 0, height+2)
	out = append(out, m.header())
	for i := range height {
		line := ""
		if i < len(body) {
			line = body[i]
		}
		out = append(out, line+m.st.space(m.opts.Width-lipgloss.Width(line)))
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
