package tui

import (
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// AgentsData is the content of the Agents screen (spec section 10.1).
type AgentsData struct {
	// Slots are the agent slots, in the order of the config.
	Slots []Slot
}

// Slot is a profile and the run in it.
type Slot struct {
	Profile string
	// Run is the run in the slot; nil: the slot is free.
	Run *SlotRun
}

// SlotRun is a run in a slot.
type SlotRun struct {
	// ID is the id of the run; s stops it.
	ID string
	// Ticket is the ticket as the screen shows it, service#211; Ref is its
	// reference, gh:acme/service#211.
	Ticket, Ref string
	// Hold is the hold reason of the ticket; "": no hold.
	Hold string
	// URL is the ticket in the tracker, PR the URL of its pull request;
	// "": none.
	URL, PR string
	Stage   string
	// Detail is the progress in the stage: "slice 3", "round 2 of 3".
	Detail  string
	Started time.Time
	// Lease is the length of the lease; LeaseUntil is when it runs out.
	Lease      time.Duration
	LeaseUntil time.Time
	// Card is the ticket of the run.
	Card TicketCard
}

// TicketCard is what the ticket panel shows of the ticket of a run.
type TicketCard struct {
	Title, State string
	// Priority and Size are the labels of the ticket: "P1", "M".
	Priority, Size string
	// Attempt is the attempt of the task, of MaxAttempts.
	Attempt, MaxAttempts int
	Branch               string
	Needs                []Need
	// RunSpend is the spend of the run; TicketSpend of the ticket, of
	// TicketBudget. In dollars.
	RunSpend, TicketSpend, TicketBudget float64
	// Checkpoint is the last checkpoint; nil: none yet.
	Checkpoint *Checkpoint
}

// Need is a ticket that a ticket waits for, and its state.
type Need struct {
	Ticket, State string
}

// Checkpoint is a checkpoint of a run.
type Checkpoint struct {
	At      time.Time
	Summary string
}

// openLog opens the full log of the run with Options.RunLog; the footer
// shows why it failed.
func (m Model) openLog(run string) Model {
	if m.opts.RunLog == nil {
		return m
	}
	lines, err := m.opts.RunLog(run)
	if err != nil {
		m.refusal = err.Error()
		return m
	}
	m.log = &runLog{run: run, lines: lines}
	return m
}

// logKey handles a key while the run log is open: j and k scroll it, esc
// closes it.
func (m Model) logKey(msg tea.KeyMsg) (_ Model, ok bool) {
	l := *m.log
	switch msg.String() {
	case "esc":
		m.log = nil
		return m, true
	case "j", "down":
		l.top = min(l.top+1, max(len(l.lines)-(m.bodyHeight()-2), 0))
	case "k", "up":
		l.top = max(l.top-1, 0)
	default:
		return m, false
	}
	m.log = &l
	return m, true
}

// logPanel is the open run log full-screen, in height lines.
func (m Model) logPanel(height int) []string {
	w := m.opts.Width - 4
	var body []string
	for _, line := range m.log.lines[min(m.log.top, len(m.log.lines)):] {
		body = append(body, m.st.fg(RoleText).Render(line))
	}
	counter := fmt.Sprintf("%d lines", len(m.log.lines))
	out := m.panel("Log "+m.log.run, counter, body, w, height, true, fillRange{})
	for i := range out {
		out[i] = m.st.space(2) + out[i]
	}
	return out
}

// narrowWidth is the width under which the right panels are hidden (spec
// section 10.0).
const narrowWidth = 100

// runs are the runs of the busy slots, in the order of the slots.
func (m Model) runs() []*SlotRun {
	var out []*SlotRun
	for _, sl := range m.opts.Agents.Slots {
		if sl.Run != nil {
			out = append(out, sl.Run)
		}
	}
	return out
}

// busy is the number of busy slots.
func (m Model) busy() int { return len(m.runs()) }
