package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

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
	// Waiting are the items that wait for a human, in the order of the
	// Decisions screen; their number is the number on the Decisions tab
	// (spec section 10.3).
	Waiting []WaitingItem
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

// PollData is the data of all TUI screens from one poll of the daemon.
type PollData struct {
	Agents   AgentsData
	Projects []Status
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
	// SaveTheme saves the theme that T selected (spec section 10.5); nil:
	// the choice is not saved.
	SaveTheme func(name string) error
	// Agents is the content of the Agents screen.
	Agents AgentsData
	// Poll gives the data of all screens on each PollMsg;
	// nil: the data stays as in Agents and Projects.
	Poll func() (PollData, error)
	// Clock is the clock of the TUI: run times, ages and leases use it;
	// nil: time.Now.
	Clock func() time.Time
	// Decide does a decision of the Decisions screen with the API call of
	// its CLI command and returns the status of each project after it
	// (spec section 10.3); nil: the screen calls nothing.
	Decide func(Decision) ([]Status, error)
	// OpenURL opens a pull request in the browser (spec section 10.4);
	// nil: g opens nothing.
	OpenURL func(url string) error
	// RunLog gives the lines of the full log of a run, for l on the Agents
	// screen (spec section 10.4); nil: l shows nothing.
	RunLog func(run string) ([]string, error)
}

// PollMsg asks the model to call Options.Poll. The model sends it to
// itself every pollEvery.
type PollMsg struct{}

type refreshResult struct {
	data     PollData
	err      error
	revision uint64
}

type decisionResult struct {
	statuses []Status
	err      error
}

// Model is the Bubble Tea model of istari top.
type Model struct {
	inbox    inboxState
	revision uint64
	opts     Options
	st       styles
	tab      int
	project  int
	// help reports whether the help with the keys and the legend is open.
	help bool
	// helpTop is the first help line on screen; j and k scroll the help
	// when it is taller than the body (spec section 10.0).
	helpTop int
	// failure is the last failure to show under the header, or "".
	failure string
	// row is the selected line of the Tickets table.
	row int
	// previewTop is the first preview line for previewRef.
	previewTop   int
	previewRef   string
	runsOpen     bool
	runSelection int
	journalOpen  bool
	answersOpen  bool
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
	// lastData is when the model last read all data (spec section 10).
	lastData time.Time
	// frame is the frame of the indicator of a working agent.
	frame int
	// sel is the index of the selected run among the busy slots.
	sel int
	// item is the index of the selected item of the Decisions screen.
	item int
	// prompt is the text input or the confirmation of a decision in the
	// footer; nil: none is open.
	prompt *prompt
	// refusal is why the API refused the last decision, for the footer;
	// "": none.
	refusal string
	// log is the full run log that l opened; nil: none is open.
	log         *runLog
	history     bool
	doneOpen    bool
	needsOnly   bool
	boardFilter int
	pending     bool
	feedback    string
}

// runLog is the full log of a run, full-screen on the Agents screen.
type runLog struct {
	run   string
	lines []string
	// top is the first line on screen; j and k scroll the log.
	top int
}

// New returns the TUI on the first tab and the first project.
func New(o Options) Model {
	if o.Clock == nil {
		o.Clock = time.Now
	}
	return Model{opts: o, st: newStyles(o.Theme, o.Profile), lastData: o.Clock()}
}

// now is the time of the clock.
func (m Model) now() time.Time { return m.opts.Clock() }

// pollEvery is the time between polls of the daemon state (spec section 10).
const pollEvery = 500 * time.Millisecond

// tick sends a PollMsg after pollEvery.
func tick() tea.Cmd {
	return tea.Tick(pollEvery, func(time.Time) tea.Msg { return PollMsg{} })
}

// Init starts the poll ticks of the Agents screen; nil without
// Options.Poll. The status comes with the options.
func (m Model) Init() tea.Cmd {
	if m.opts.Poll == nil {
		return nil
	}
	return tick()
}

// Update handles a key or a window size message.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case refreshResult:
		if !m.pending && msg.revision == m.revision {
			m = m.applyPoll(msg.data, msg.err)
		}
		return m, tick()
	case decisionResult:
		m.revision++
		m.pending = false
		if msg.err != nil {
			m.feedback = ""
			m.refusal = msg.err.Error()
			return m, nil
		}
		if m.prompt != nil && m.prompt.multiline {
			m.prompt = nil
		}
		m.opts.Projects = msg.statuses
		m.project = min(m.project, max(len(msg.statuses)-1, 0))
		if m.inbox.active {
			m = m.switchInbox(m.inbox.project)
		}
		m.feedback = "action completed"
		return m, nil
	case tea.MouseMsg:
		if m.inbox.active {
			if m.prompt == nil && !m.pending {
				m = m.inboxMouse(msg)
			}
			return m, nil
		}
		if m.help || m.prompt != nil || m.log != nil || m.fullPreview || msg.Button != tea.MouseButtonLeft || msg.Action != tea.MouseActionRelease {
			return m, nil
		}
		var hits []cardHit
		failures := len(m.failureLines())
		m.drawBoard(m.bodyHeight()-failures, &hits)
		y := msg.Y - 1 - failures
		for _, hit := range hits {
			if msg.X >= hit.left && msg.X < hit.right && y >= hit.top && y < hit.bottom {
				m.row = hit.index
				m = m.openBoardDetail(hit.ref)
				break
			}
		}
	case PollMsg:
		m.frame++
		if poll := m.opts.Poll; poll != nil {
			if m.inbox.active {
				revision := m.revision
				return m, func() tea.Msg { data, err := poll(); return refreshResult{data, err, revision} }
			}
			m = m.applyPoll(poll())
		}
		return m, tick()
	case tea.WindowSizeMsg:
		m.opts.Width, m.opts.Height = msg.Width, msg.Height
	case tea.KeyMsg:
		if m.pending {
			return m, nil
		}
		// The refusal of the last action shows until the next key.
		m.refusal = ""
		if m.prompt != nil && !m.help {
			if m.prompt.multiline && (!m.prompt.editor.preview || msg.String() != "y" || !m.answerOpen(m.prompt) || m.opts.Decide == nil) {
				return m.editAnswer(msg), nil
			}
			if !m.prompt.typing && msg.String() == "y" && m.opts.Decide != nil {
				d, decide := m.prompt.d, m.opts.Decide
				if !m.prompt.multiline {
					m.prompt = nil
				}
				m.pending, m.feedback = true, "action pending"
				return m, func() tea.Msg {
					statuses, err := decide(d)
					return decisionResult{statuses: statuses, err: err}
				}
			}
			// While a prompt is open, every key goes to it.
			return m.promptKey(msg), nil
		}
		if m.inbox.active {
			return m.inboxKey(msg)
		}
		if msg.String() == "0" && !m.filtering {
			return m.Inbox(), nil
		}
		if !m.help {
			if m.filtering {
				return m.ticketsFilterKey(msg), nil
			}
			switch msg.String() {
			case "f":
				m.boardFilter = (m.boardFilter + 1) % 5
				m.needsOnly = m.boardFilter == 2
				return m, nil
			case "/":
				m.filtering = true
				return m, nil
			case "D":
				m.doneOpen = !m.doneOpen
				return m, nil
			}
			if msg.String() == "n" {
				m.needsOnly = !m.needsOnly
				m.boardFilter = 0
				if m.needsOnly {
					m.boardFilter = 2
				}
				return m, nil
			}
			if msg.String() == "H" {
				m.history = !m.history
				return m, nil
			}
		}
		if m.tab == tabAgents && !m.help {
			if next, ok := m.boardKey(msg); ok {
				return next, nil
			}
		}
		if m.tab == tabTickets && !m.help {
			if next, ok := m.ticketsKey(msg); ok {
				return next, nil
			}
		}
		if m.tab == tabDecisions && !m.help {
			if next, ok := m.decisionsKey(msg); ok {
				return next, nil
			}
		}
		switch k := msg.String(); k {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "1", "2", "3":
			// The full-screen panel belongs to the screen it opened on.
			m.tab, m.fullPreview = int(k[0]-'1'), false
		case "P":
			if len(m.opts.Projects) > 0 {
				m.project = (m.project + 1) % len(m.opts.Projects)
				m.sel, m.row, m.item, m.previewTop = 0, 0, 0, 0
			}
		case "?":
			m.help, m.helpTop = !m.help, 0
		case "esc":
			m.help, m.helpTop = false, 0
		case "T":
			m = m.nextTheme()
		case "j", "down":
			if m.help {
				m.helpTop = min(m.helpTop+1, m.helpBottom())
				break
			}
			m.sel = min(m.sel+1, max(m.busy()-1, 0))
		case "k", "up":
			if m.help {
				m.helpTop = max(m.helpTop-1, 0)
				break
			}
			m.sel = max(min(m.sel, m.busy()-1)-1, 0)
		}
	}
	return m, nil
}

// ticketsFilterKey sends text input to the existing search editor.
func (m Model) ticketsFilterKey(msg tea.KeyMsg) Model {
	next, _ := m.ticketsKey(msg)
	return next
}

// applyPoll updates the screens from Options.Poll. When it
// fails, the screen keeps the content it has and shows the failure.
func (m Model) applyPoll(data PollData, err error) Model {
	selected := ""
	var rows []TicketRow
	if !m.inbox.active {
		rows = m.boardRows()
	}
	if len(rows) > 0 {
		selected = rows[min(m.row, len(rows)-1)].Ref
	}
	if err != nil {
		m.pollFailure = fmt.Sprintf("poll: %v", err)
		return m
	}
	m.opts.Agents, m.opts.Projects, m.pollFailure = data.Agents, data.Projects, ""
	m.lastData = m.now()
	m.project = min(m.project, max(len(m.opts.Projects)-1, 0))
	if m.inbox.active {
		queue := m.inboxRows(false)
		idx := m.inboxIndex(queue)
		if len(queue) > 0 && queue[idx].ticket.Ref != m.inbox.ref && m.prompt == nil {
			return m.pickInbox(queue, idx)
		}
		if len(queue) > 0 {
			m.project = queue[idx].project
		}
		return m
	}
	m.sel = min(m.sel, max(m.busy()-1, 0))
	for _, row := range m.status().Tickets {
		if row.Ref != selected || !m.boardMatches(row) {
			continue
		}
		switch row.State {
		case "done":
			m.doneOpen = true
			if !row.Completed.IsZero() && row.Completed.UTC().Format("2006-01-02") != m.now().UTC().Format("2006-01-02") {
				m.history = true
			}
		case "canceled":
			m.history = true
		}
	}
	rows = m.boardRows()
	m.row = min(m.row, max(len(rows)-1, 0))
	for i, row := range rows {
		if row.Ref == selected {
			m.row = i
			break
		}
	}
	m.item = min(m.item, max(len(m.waiting())-1, 0))
	return m
}

// nextTheme selects the theme after the current one in Options.Themes and
// saves the choice. Only the colors change (spec section 10.5).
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
	if m.prompt != nil && m.prompt.multiline {
		return m.answerView()
	}
	if m.inbox.active {
		return m.inboxView(nil)
	}
	height := m.bodyHeight()
	body := m.failureLines()
	switch {
	case m.help:
		body = append(body, m.helpLines()[min(m.helpTop, m.helpBottom()):]...)
	case m.tab == 0:
		body = append(body, m.boardBody(height-len(body))...)
	case m.tab == tabTickets:
		body = append(body, m.ticketsScreen(height-len(body))...)
	case m.tab == tabDecisions:
		body = append(body, m.decisionsScreen(height-len(body))...)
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

// bodyHeight is the number of lines between the header and the footer.
func (m Model) bodyHeight() int { return max(m.opts.Height-2, 1) }

// failureLines are the failures that the body shows above the screen.
func (m Model) failureLines() []string {
	var out []string
	for _, f := range []string{m.pollFailure, m.failure} {
		if f != "" {
			out = append(out, m.st.space(2)+m.st.fg(RoleErr).Render("✗ "+f))
		}
	}
	return out
}

// helpBottom is the largest helpTop: the one that puts the last help line
// on the last line of the body.
func (m Model) helpBottom() int {
	return max(len(m.helpLines())-(m.bodyHeight()-len(m.failureLines())), 0)
}

// status is the status of the selected project.
func (m Model) status() Status {
	if len(m.opts.Projects) == 0 {
		return Status{}
	}
	return m.opts.Projects[m.project]
}
