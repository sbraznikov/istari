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
	// Agents is the content of the Agents screen.
	Agents AgentsData
	// Poll gives the content of the Agents screen again on each PollMsg;
	// nil: the content stays as in Agents.
	Poll func() (AgentsData, error)
	// Events reads a page of the events of the log after a cursor, in the
	// order of the log; the empty cursor reads from the start, an empty
	// page is the end. nil: the Events screen stays empty.
	Events func(after store.Cursor) ([]store.Event, error)
	// Copy puts text on the clipboard of the terminal; nil: c on the
	// Events screen copies nothing.
	Copy func(text string) error
	// Clock is the clock of the TUI: run times, ages, leases and the
	// Events screen use it; nil: time.Now.
	Clock func() time.Time
}

// PollMsg asks the model to call Options.Poll. The model sends it to
// itself every pollEvery.
type PollMsg struct{}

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
	// row is the selected line of the Tickets table.
	row int
	// filter is the text that the Tickets rows must contain; filtering
	// reports whether its line takes the keys.
	filter    string
	filtering bool
	// sortBy is the order of the Tickets table, one of sortNames.
	sortBy int
	// fullPreview reports whether the preview of the selected ticket is
	// open full-screen, in a narrow terminal.
	fullPreview bool
	// pollFailure is why the last poll failed, or "" when it succeeded.
	pollFailure string
	// frame is the frame of the indicator of a working agent.
	frame int
	// sel is the index of the selected run among the busy slots.
	sel int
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

// now is the time of the clock.
func (m Model) now() time.Time { return m.opts.Clock() }

// pollEvery is the time between two polls: a new harness event shows
// within a second (spec section 10.1).
const pollEvery = 500 * time.Millisecond

// tick sends a PollMsg after pollEvery.
func tick() tea.Cmd {
	return tea.Tick(pollEvery, func(time.Time) tea.Msg { return PollMsg{} })
}

// Init starts the poll ticks of the Agents screen and the first read of
// the event log; the status comes with the options.
func (m Model) Init() tea.Cmd { return tea.Batch(m.startPoll(), m.loadEvents()) }

// startPoll is the first poll tick; nil without Options.Poll.
func (m Model) startPoll() tea.Cmd {
	if m.opts.Poll == nil {
		return nil
	}
	return tick()
}

// Update handles a key or a window size message.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case PollMsg:
		m = m.poll()
		m.frame++
		return m, tick()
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
				m.sel, m.row = 0, 0
			}
		case "?":
			m.help = true
		case "esc":
			m.help = false
		case "T":
			m = m.nextTheme()
		case "j", "down":
			m.sel = min(m.sel+1, max(m.busy()-1, 0))
		case "k", "up":
			m.sel = max(min(m.sel, m.busy()-1)-1, 0)
		}
	}
	return m, nil
}

// poll takes the content of the Agents screen from Options.Poll. When it
// fails, the screen keeps the content it has and shows the failure.
func (m Model) poll() Model {
	if m.opts.Poll == nil {
		return m
	}
	data, err := m.opts.Poll()
	if err != nil {
		m.pollFailure = fmt.Sprintf("poll: %v", err)
		return m
	}
	m.opts.Agents, m.pollFailure = data, ""
	return m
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

// View draws the header, the body and the footer. The body is the help
// when it is open, else the screen of the tab.
func (m Model) View() string {
	height := max(m.opts.Height-2, 1)
	var body []string
	for _, f := range []string{m.pollFailure, m.failure} {
		if f != "" {
			body = append(body, m.st.space(2)+m.st.fg(RoleErr).Render("✗ "+f))
		}
	}
	switch {
	case m.help:
		body = append(body, m.helpLines()...)
	case m.tab == 0:
		body = append(body, m.agentsBody(height-len(body))...)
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
