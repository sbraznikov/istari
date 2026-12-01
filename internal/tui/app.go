package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sbraznikov/istari/internal/store"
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
	// Spend is the spend of the day against the daily budget; nil: not
	// known, the header shows "$—".
	Spend *Spend
	// Tickets are the open tickets of the project, with the children of
	// its tickets from other projects (spec section 10.2).
	Tickets []TicketRow
	// DoneToday is the number of the project's tickets done today.
	DoneToday int
}

// Spend is the spend of the day against the daily budget, in dollars.
// Budget 0 is no cap: the header shows the spend and no meter.
type Spend struct {
	Spent, Budget float64
}

// Options configures the TUI.
type Options struct {
	// Theme is the theme at the start.
	Theme Theme
	// Profile is the color support of the terminal.
	Profile Profile
	// Projects holds the status of each project; P cycles through them.
	Projects []Status
	// Width and Height are the size of the terminal; a window size
	// message changes them.
	Width, Height int
	// Themes are the themes that T goes through, in order.
	Themes []Theme
	// SaveTheme saves the theme that T selected (spec section 10.6); nil:
	// the choice is not saved.
	SaveTheme func(name string) error
	// Events reads a page of the events of the log after a cursor, in the
	// order of the log; the empty cursor reads from the start, an empty
	// page is the end. nil: the Events screen stays empty.
	Events func(after store.Cursor) ([]store.Event, error)
	// Copy puts text on the clipboard of the terminal; nil: c on the
	// Events screen copies nothing.
	Copy func(text string) error
	// Clock is the clock of the TUI; nil: time.Now.
	Clock func() time.Time
}

// Model is the Bubble Tea model of istari top.
type Model struct {
	opts    Options
	st      styles
	tab     int
	project int
	// help reports whether the help with all keys is open.
	help bool
	// failure is the last failure to show under the header, or "".
	failure string
	// sel is the selected line of the Tickets table.
	sel int
	// filter is the text that the Tickets rows must contain; filtering
	// reports whether its line takes the keys.
	filter    string
	filtering bool
	// sortBy is the order of the Tickets table, one of sortNames.
	sortBy int
	// fullPreview reports whether the preview of the selected ticket is
	// open full-screen, in a narrow terminal.
	fullPreview bool
	// log is the state of the Events screen.
	log eventLog
	// ticket is the ticket that t selected on the Events screen.
	ticket string
}

// Ticket returns the ticket that t selected on the Events screen, or ""
// when t was not pressed. The Tickets screen opens it.
func (m Model) Ticket() string { return m.ticket }

// New returns the TUI on the first tab and the first project.
func New(o Options) Model {
	if o.Clock == nil {
		o.Clock = time.Now
	}
	return Model{opts: o, st: newStyles(o.Theme, o.Profile)}
}

// Init starts the first read of the event log; the status comes with the
// options.
func (m Model) Init() tea.Cmd { return m.loadEvents() }

// Update handles a key or a window size message.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.opts.Width, m.opts.Height = msg.Width, msg.Height
	case eventsMsg:
		return m.eventsRead(msg)
	case followMsg:
		if msg.chain != m.log.chain {
			return m, nil // the tick of a chain that f ended
		}
		return m.follow()
	case tea.KeyMsg:
		if m.tab == tabTickets && !m.help {
			if next, ok := m.ticketsKey(msg); ok {
				return next, nil
			}
		}
		if m.tab == tabEvents && !m.help {
			if next, cmd, ok := m.eventsKey(msg); ok {
				return next, cmd
			}
		}
		switch k := msg.String(); k {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "1", "2", "3", "4":
			m.tab = int(k[0] - '1')
		case "P":
			if len(m.opts.Projects) > 0 {
				m.project = (m.project + 1) % len(m.opts.Projects)
				m.sel = 0
			}
		case "?":
			m.help = true
		case "esc":
			m.help = false
		case "T":
			m = m.nextTheme()
		}
	}
	return m, nil
}

// nextTheme selects the theme after the current one in Options.Themes and
// saves the choice. Only the colors change (spec section 10.6).
func (m Model) nextTheme() Model {
	if len(m.opts.Themes) == 0 {
		return m
	}
	i := slices.IndexFunc(m.opts.Themes, func(th Theme) bool { return th.Name == m.opts.Theme.Name })
	m.opts.Theme = m.opts.Themes[(i+1)%len(m.opts.Themes)]
	m.st = newStyles(m.opts.Theme, m.opts.Profile)
	m.failure = ""
	if m.opts.SaveTheme != nil {
		if err := m.opts.SaveTheme(m.opts.Theme.Name); err != nil {
			m.failure = fmt.Sprintf("theme %s not saved: %v", m.opts.Theme.Name, err)
		}
	}
	return m
}

// View draws the header, the body and the footer. The body is empty or the
// help: the content of the screens is not part of the shell.
func (m Model) View() string {
	height := max(m.opts.Height-2, 1)
	var body []string
	if m.failure != "" {
		body = append(body, m.st.space(2)+m.st.fg(RoleErr).Render("✗ "+m.failure))
	}
	switch {
	case m.help:
		body = append(body, m.helpLines()...)
	case m.tab == tabTickets:
		body = append(body, m.ticketsScreen(height-len(body))...)
	case m.tab == tabEvents:
		body = append(body, m.eventsPanel(height-len(body))...)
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
