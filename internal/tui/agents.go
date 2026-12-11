package tui

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// AgentsData is the content of the Agents screen (spec section 10.1).
type AgentsData struct {
	// Slots are the agent slots, in the order of the config.
	Slots []Slot
	// Queue holds the ready tasks, then the tickets on hold.
	Queue []QueueItem
}

// QueueItem is a ready task or a ticket on hold.
type QueueItem struct {
	Ticket string
	// Stage is the stage of a ready task.
	Stage string
	// Hold is the hold reason of a ticket on hold; "": a ready task.
	Hold string
	// Since is when the hold was set.
	Since time.Time
}

// holdLabels are the short names of the hold reasons in the queue
// (docs/tui/agents.png: "decision", "budget").
var holdLabels = map[string]string{
	"needs_input":        "decision",
	"budget_exceeded":    "budget",
	"attempts_exhausted": "attempts",
	"paused":             "paused",
	"waiting_dependency": "dependency",
	"waiting_zone":       "zone",
	"waiting_release":    "release",
}

// holdRole is the color of a hold: red for a limit, yellow for a wait
// (spec section 10.0).
func holdRole(reason string) Role {
	if reason == "budget_exceeded" || reason == "attempts_exhausted" {
		return RoleErr
	}
	return RoleWarn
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
	// Activity is the stream of the run, the oldest first.
	Activity []Activity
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

// stepperStages are the stages of the stage stepper, in pipeline order.
var stepperStages = []string{"refine", "plan", "implement", "review", "approval", "done"}

// spinner are the frames of the indicator of a working agent: the only
// motion on the screen (spec section 10.0).
var spinner = []rune("⣾⣽⣻⢿⡿⣟⣯⣷")

// leftWidth is the width of the left column at a terminal width: 56 of
// 160 columns, as in docs/tui/agents.png.
func leftWidth(width int) int { return (width - 6) * 37 / 100 }

// agentsBody is the body of the Agents screen in height lines.
func (m Model) agentsBody(height int) []string {
	if m.log != nil {
		return m.logPanel(height)
	}
	narrow := m.opts.Width < narrowWidth
	// right are the ticket and the activity of the selected run, rw wide.
	right := func(rw int) []string {
		out := m.ticketPanel(rw)
		out = append(out, m.st.space(rw))
		return append(out, m.activityPanel(rw, height-len(out))...)
	}
	if narrow && m.fullPreview {
		out := right(m.opts.Width - 4)
		for i := range out {
			out[i] = m.st.space(2) + out[i] + m.st.space(2)
		}
		return out
	}
	lw := leftWidth(m.opts.Width)
	if narrow {
		lw = m.opts.Width - 4
	}
	left := m.agentsPanel(lw)
	left = append(left, m.st.space(lw))
	left = append(left, m.queuePanel(lw, height-len(left))...)
	rw := m.opts.Width - lw - 6
	var rightLines []string
	if !narrow {
		rightLines = right(rw)
	}
	out := make([]string, height)
	for i := range out {
		l := m.st.space(lw)
		if i < len(left) {
			l = left[i]
		}
		out[i] = m.st.space(2) + l + m.st.space(2)
		if narrow {
			continue
		}
		r := m.st.space(rw)
		if i < len(rightLines) {
			r = rightLines[i]
		}
		out[i] += r + m.st.space(2)
	}
	return out
}

// agentsKey handles a key of the Agents screen; ok reports whether the key
// was one (spec section 10.4).
func (m Model) agentsKey(msg tea.KeyMsg) (_ Model, ok bool) {
	if m.log != nil {
		return m.logKey(msg)
	}
	if m.fullPreview {
		if msg.Type != tea.KeyEsc {
			return m, false
		}
		m.fullPreview = false
		return m, true
	}
	if msg.Type == tea.KeyEnter {
		m.fullPreview = m.opts.Width < narrowWidth
		return m, true
	}
	r := m.selected()
	if r == nil {
		return m, false
	}
	switch msg.String() {
	case "s":
		m.prompt = &prompt{
			d:        Decision{Action: DecisionStop, Item: WaitingItem{Ticket: r.Ref}, Run: r.ID},
			question: "stop the run " + r.ID + " of " + r.Ticket,
		}
	case "p":
		m.prompt = pausePrompt(WaitingItem{Ticket: r.Ref}, r.Hold)
	case "o":
		return m.open(r.URL), true
	case "g":
		return m.open(r.PR), true
	case "l":
		return m.openLog(r.ID), true
	default:
		return m, false
	}
	return m, true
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

// selected is the selected run; nil: no slot is busy. A selection past
// the last run, after a run ended, selects the last run.
func (m Model) selected() *SlotRun {
	runs := m.runs()
	if len(runs) == 0 {
		return nil
	}
	return runs[min(m.sel, len(runs)-1)]
}

// ticketPanel is the ticket of the selected run: title, state, stage
// stepper, branch, needs, spend and the last checkpoint.
func (m Model) ticketPanel(width int) []string {
	s := m.st
	inner := width - 4
	r := m.selected()
	if r == nil {
		return s.panel("Ticket", "", false, width, 3, []string{s.fg(RoleTextDim).Render("no run")}, fillRange{})
	}
	c := r.Card
	dim := s.fg(RoleTextDim)
	counter := dim.Render(fmt.Sprintf("%s · size %s · attempt %d of %d", c.Priority, c.Size, c.Attempt, c.MaxAttempts))
	title := s.spread(s.fg(RoleText).Bold(true).Render(c.Title), s.chip(RoleBg, RoleAccent, c.State), inner)

	needs := dim.Render("—")
	if len(c.Needs) > 0 {
		var parts []string
		for _, n := range c.Needs {
			parts = append(parts, s.fg(RoleAccent).Render(n.Ticket)+s.space(1)+dim.Render(n.State))
		}
		needs = strings.Join(parts, dim.Render(", "))
	}
	checkpoint := dim.Render("—")
	if cp := c.Checkpoint; cp != nil {
		checkpoint = s.fg(RoleText).Render(cp.At.Format("15:04")) + s.space(1) + dim.Render(cp.Summary)
	}
	spend := s.fg(RoleText).Render("$"+money(c.RunSpend)) + dim.Render(" · ticket $"+money(c.TicketSpend)+" / $"+money(c.TicketBudget))
	field := func(label, value string) string { return dim.Render(fmt.Sprintf("%-10s ", label)) + value }
	half := inner / 2
	content := []string{
		title,
		m.stepper(r.Stage),
		"",
		s.fit(field("branch", s.fg(RoleText).Render(c.Branch)), half) + field("run", spend),
		s.fit(field("needs", needs), half) + field("checkpoint", checkpoint),
	}
	return s.panel(r.Ticket, counter, false, width, len(content)+2, content, fillRange{})
}

// stepper is the stage stepper: the stages before stage done (✓, green),
// stage the current one (●, accent), the others next (○, dimmed).
func (m Model) stepper(stage string) string {
	s := m.st
	cur := slices.Index(stepperStages, stage)
	var parts []string
	for i, name := range stepperStages {
		switch {
		case cur < 0 || i > cur:
			parts = append(parts, s.fg(RoleTextDim).Render("○ "+name))
		case i == cur:
			parts = append(parts, s.fg(RoleAccent).Bold(true).Render("● "+name))
		default:
			parts = append(parts, s.fg(RoleOK).Render("✓ "+name))
		}
	}
	return strings.Join(parts, s.fg(RoleTextDim).Render(" ── "))
}

// agentsPanel is the Agents panel: a card per slot, the busy ones with two
// lines, the free ones dimmed.
func (m Model) agentsPanel(width int) []string {
	s := m.st
	inner := width - 4
	now := m.now()
	var content []string
	var fill fillRange
	busy := 0
	for i, sl := range m.opts.Agents.Slots {
		if i > 0 {
			content = append(content, "")
		}
		r := sl.Run
		if r == nil {
			content = append(content, s.spread(s.fg(RoleTextDim).Render("○ "+sl.Profile), s.fg(RoleTextDim).Render("idle"), inner))
			continue
		}
		busy++
		cs := s
		if r == m.selected() {
			cs = s.filled()
			fill = fillRange{len(content), len(content) + 2}
		}
		color := RoleOK
		if r.Stage == "review" {
			color = RoleReview
		}
		frame := spinner[(m.frame+i)%len(spinner)]
		left := cs.fg(color).Render(string(frame)) + cs.space(1) + cs.fg(RoleText).Bold(true).Render(sl.Profile)
		right := cs.fg(RoleAccent).Render(r.Ticket) + cs.space(2) + cs.fg(RoleTextDim).Render(age(now.Sub(r.Started)))
		content = append(content, cs.spread(left, right, inner))
		stage := r.Stage
		if r.Detail != "" {
			stage += " · " + r.Detail
		}
		content = append(content, cs.spread(cs.fg(RoleTextDim).Render("  "+stage), cs.fg(RoleTextDim).Render("lease ")+cs.leaseBar(r, now), inner))
	}
	counter := s.fg(RoleTextDim).Render(fmt.Sprintf("%d of %d busy", busy, len(m.opts.Agents.Slots)))
	return s.panel("Agents", counter, true, width, len(content)+2, content, fill)
}

// queuePanel is the Queue panel in height lines: the ready tasks with
// their stage, then the tickets on hold with the reason and the age.
func (m Model) queuePanel(width, height int) []string {
	s := m.st
	inner := width - 4
	var content []string
	ready, held := 0, 0
	for _, q := range m.opts.Agents.Queue {
		if q.Hold == "" {
			ready++
			content = append(content, s.spread(s.fg(RoleTextDim).Render("·")+s.space(1)+s.fg(RoleAccent).Render(q.Ticket), s.fg(RoleText).Render(q.Stage), inner))
			continue
		}
		held++
		label, ok := holdLabels[q.Hold]
		if !ok {
			label = q.Hold
		}
		role := holdRole(q.Hold)
		right := s.fg(role).Render(label) + s.space(2) + s.fg(RoleTextDim).Render(age(m.now().Sub(q.Since)))
		content = append(content, s.spread(s.fg(role).Render("◐")+s.space(1)+s.fg(RoleAccent).Render(q.Ticket), right, inner))
	}
	counter := s.fg(RoleTextDim).Render(fmt.Sprintf("%d ready · %d on hold", ready, held))
	return s.panel("Queue", counter, false, width, height, content, fillRange{})
}

// leaseCells is the width of the lease bar.
const leaseCells = 8

// leaseBar is the remaining lease of r: filled cells "━" for the share
// left, so that it reads without color too (spec section 10.0). It is
// yellow under half the lease and red under a fifth.
func (s styles) leaseBar(r *SlotRun, now time.Time) string {
	share := 0.0
	if r.Lease > 0 {
		share = float64(r.LeaseUntil.Sub(now)) / float64(r.Lease)
	}
	filled := min(max(int(math.Round(share*leaseCells)), 0), leaseCells)
	color := RoleOK
	switch {
	case share < 0.2:
		color = RoleErr
	case share < 0.5:
		color = RoleWarn
	}
	return s.fg(color).Render(strings.Repeat("━", filled)) + s.fg(RoleBorder).Render(strings.Repeat("─", leaseCells-filled))
}
