package tui

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// TicketRow is an open ticket on the Tickets screen (spec section 10.2).
type TicketRow struct {
	// Ref is the ticket's reference, gh:acme/service#210; the screen shows
	// service#210.
	Ref   string
	Title string
	// URL is the ticket in the tracker; "": not known.
	URL string
	// Priority is P0…P3; "": the default, P2.
	Priority string
	// Size is XS…XL; "": not sized, the table shows "·".
	Size  string
	State string
	// DeliveryMode and TargetBranch are the recorded delivery selection.
	// Empty fields mean that the selection is not known.
	DeliveryMode, TargetBranch string
	// Hold is the hold reason; "": no hold.
	Hold string
	// Waiting is the queue reason or blocker reported by ticket.list.
	Waiting string
	// Round is the review round and Rounds the rounds the ticket may have
	// (spec section 7.6); the table shows them next to in_review.
	Round, Rounds int
	// Refining is true while a refiner task of the ticket is open; the
	// table shows "refining" next to new.
	Refining bool
	// Age is the time since the ticket entered its state.
	Age time.Duration
	// Spent is the spend of the ticket's runs, in dollars.
	Spent float64
	// Budget is the ticket's budget, in dollars; 0: none, the preview
	// shows "$—".
	Budget float64
	// Needs are the tickets this one waits for, as its text names them.
	Needs []string
	// Soft are dependencies that permit work before delivery.
	Soft []string
	// Children are the references of the tickets a split made of this one
	// (spec section 4.5); the table shows them under it.
	Children []string
	// CompletedChildren counts children in done, including other projects.
	CompletedChildren int
	// Updated is the last recorded activity. Completed is the completion time.
	Updated, Completed time.Time
	// Journal is the ticket journal in order, and WorkState the work state
	// it gives: the preview shows what the ticket in the tracker shows
	// (spec sections 4.6 and 10.2).
	Journal   []journal.Entry
	WorkState journal.WorkState
	// Runs are the recorded attempts for this ticket, in feed order.
	Runs []TicketRun
}

// TicketRun is the run metadata shown in expandable run history.
type TicketRun struct {
	ID, Profile, State        string
	Started, Ended            time.Time
	Cost                      float64
	InputTokens, OutputTokens int64
}

// entry is a line of the table: a ticket, its depth in the tree of
// children, whether it is the last child of its parent, and the parent.
type entry struct {
	row    TicketRow
	depth  int
	last   bool
	parent string
}

// entries are the lines of the table: each ticket that is no child of
// another one in the list, sorted, each with its children under it in the
// selected order. A ticket shows once, also when two tickets name it.
func (m Model) entries() []entry {
	rows := m.status().Tickets
	byRef := map[string]TicketRow{}
	for _, r := range rows {
		byRef[r.Ref] = r
	}
	isChild := map[string]bool{}
	for _, r := range rows {
		for _, c := range r.Children {
			isChild[c] = true
		}
	}
	var roots []TicketRow
	for _, r := range rows {
		if !isChild[r.Ref] {
			roots = append(roots, r)
		}
	}
	var out []entry
	seen := map[string]bool{}
	var walk func(level []TicketRow, depth int, parent string)
	walk = func(level []TicketRow, depth int, parent string) {
		level = slices.DeleteFunc(level, func(r TicketRow) bool { return seen[r.Ref] })
		slices.SortFunc(level, m.compare)
		for _, r := range level {
			seen[r.Ref] = true
		}
		for i, r := range level {
			out = append(out, entry{row: r, depth: depth, last: i == len(level)-1, parent: parent})
			var children []TicketRow
			for _, c := range r.Children {
				if child, ok := byRef[c]; ok {
					children = append(children, child)
				}
			}
			walk(children, depth+1, r.Ref)
		}
	}
	walk(roots, 0, "")
	return slices.DeleteFunc(out, func(e entry) bool { return !m.matches(e.row) })
}

// defaultPriority is the priority of a ticket without one (spec section 4.4).
const defaultPriority = "P2"

// priority is the ticket's priority, with the default for none.
func (r TicketRow) priority() string { return cmp.Or(r.Priority, defaultPriority) }

// The widths of the table columns, without the title: it takes the rest.
const (
	colTicket = 18
	colSize   = 4
	colStage  = 25
	colHold   = 13
	colAge    = 5
	colSpend  = 8
	// minTitle is the narrowest title column; the panel cuts the columns
	// after it that do not fit.
	minTitle = 12
)

// ticketsScreen is the body of the Tickets tab: the Tickets panel on the
// left and the preview of the selected ticket on the right, h lines high.
func (m Model) ticketsScreen(h int) []string {
	w := m.opts.Width
	entries := m.entries()
	preview := func(w int) []string {
		if sel := m.selectedRow(entries); sel >= 0 {
			return m.preview(entries[sel], w, h)
		}
		return m.panel("", "", nil, w, h, false, fillRange{})
	}
	var columns [][]string
	switch {
	case w >= narrowWidth:
		right := w * 5 / 16
		columns = [][]string{m.ticketsPanel(entries, w-right-6, h), preview(right)}
	case m.fullPreview:
		columns = [][]string{preview(w - 4)}
	default:
		columns = [][]string{m.ticketsPanel(entries, w-4, h)}
	}
	out := make([]string, h)
	for i := range h {
		line := ""
		for _, c := range columns {
			line += m.st.space(2) + c[i]
		}
		out[i] = line + m.st.space(w-lipgloss.Width(line))
	}
	return out
}

// ticketsPanel is the Tickets panel: the column titles and a row for each
// open ticket.
func (m Model) ticketsPanel(entries []entry, w, h int) []string {
	s := m.st
	inner := w - 4
	title := max(inner-colTicket-colSize-colStage-colHold-colAge-colSpend-2, minTitle)
	dim := s.fg(RoleTextDim)
	rows := m.status().Tickets
	filter := ""
	if m.filtering || m.filter != "" {
		filter = fit(inner, seg{s.fg(RoleAccent).Bold(true), "/ "}, seg{s.fg(RoleText), m.filter})
	}
	body := []string{
		m.stateCounters(rows),
		filter,
		dim.Render(pad("TICKET", colTicket) + pad("SZ", colSize) + pad("TITLE", title) + pad("STAGE", colStage) + pad("HOLD", colHold) +
			padLeft("AGE", colAge) + padLeft("$", colSpend+2)),
	}
	// The table scrolls so that the selected row stays in the panel.
	sel := m.selectedRow(entries)
	shown := max(h-2-len(body), 1)
	from := max(sel-shown+1, 0)
	fill := fillRange{}
	if sel >= 0 {
		row := len(body) + sel - from
		fill = fillRange{row, row + 1}
	}
	for i, e := range entries[from:] {
		bg := RoleBg
		if from+i == sel {
			bg = RoleSurface
		}
		body = append(body, m.ticketLine(e, title, bg))
	}
	note := strconv.Itoa(len(rows)) + " open · " + strconv.Itoa(m.status().DoneToday) + " done today"
	return m.panel(strings.TrimSpace("Tickets "+sortNames[m.sortBy]), note, body, w, h, true, fill)
}

// stateRoles are the open states in pipeline order, with the color of
// their name on the counters line (spec section 10.0).
var stateRoles = []struct {
	state string
	role  Role
}{
	{"new", RoleTextDim}, {"ready", RoleTextDim}, {"planning", RoleTextDim},
	{"in_progress", RoleAccent}, {stateInReview, RoleReview}, {stateAwaiting, RoleWarn},
}

// stateCounters is the number of open tickets in each state that has any.
func (m Model) stateCounters(rows []TicketRow) string {
	s := m.st
	var parts []string
	for _, sr := range stateRoles {
		n := 0
		for _, r := range rows {
			if r.State == sr.state {
				n++
			}
		}
		if n > 0 {
			parts = append(parts, s.fg(sr.role).Render(stateName(sr.state))+s.fg(RoleText).Render(" "+strconv.Itoa(n)))
		}
	}
	return strings.Join(parts, s.space(2))
}

// stateName is a state as the screen shows it: awaiting_approval is
// "awaiting", as in the mockup.
func stateName(state string) string {
	if state == stateAwaiting {
		return "awaiting"
	}
	return state
}

// ticketLine is one row of the table on the background bg.
func (m Model) ticketLine(e entry, title int, bg Role) string {
	s := m.st
	r := e.row
	size := cmp.Or(r.Size, "·")
	hold, holdRole, spendRole := "—", RoleTextDim, RoleText
	switch r.Hold {
	case "":
	case holdBudget:
		// A limit is red (spec section 10.0).
		hold, holdRole, spendRole = "◐ "+holdLabel(r.Hold), RoleErr, RoleErr
	case holdInput:
		// The open item of the ticket is a decision card or a question.
		hold, holdRole = "◐ input", RoleWarn
		if openDecision(r.Journal) {
			hold = "◐ decision"
		}
	default:
		hold, holdRole = "◐ "+holdLabel(r.Hold), RoleWarn
	}
	state := stateName(r.State)
	round := ""
	switch {
	case r.State == stateInReview && r.Round > 0:
		round = " " + strconv.Itoa(r.Round) + "/" + strconv.Itoa(r.Rounds)
	case r.State == stateNew && r.Refining:
		round = " refining"
	}
	tree := ""
	if e.depth > 0 {
		mark := "├ "
		if e.last {
			mark = "└ "
		}
		tree = strings.Repeat("  ", e.depth-1) + mark
	}
	// The selected row is a fill; its reference and title are bold too, so
	// that it shows without colors.
	selected := bg == RoleSurface
	return s.on(RoleTextDim, bg).Render(tree) + s.on(RoleAccent, bg).Bold(selected).Render(pad(ticketRef(r.Ref), colTicket-lipgloss.Width(tree))) +
		s.on(RoleTextDim, bg).Render(pad(size, colSize)) +
		s.on(RoleText, bg).Bold(selected).Render(pad(r.Title, title)) +
		m.stageBar(r.State, bg) + s.on(RoleText, bg).Render(" "+state) +
		s.on(RoleTextDim, bg).Render(pad(round, colStage-stageCells-1-lipgloss.Width(state))) +
		s.on(holdRole, bg).Render(pad(hold, colHold)) +
		s.on(RoleTextDim, bg).Render(padLeft(age(r.Age), colAge)) +
		s.on(spendRole, bg).Render(padLeft(strconv.FormatFloat(r.Spent, 'f', 2, 64), colSpend+2))
}

// The states and the hold that the table shows in their own way.
const (
	stateNew      = "new"
	stateInReview = "in_review"
	stateAwaiting = "awaiting_approval"
	holdBudget    = "budget_exceeded"
	holdInput     = "needs_input"
)

// openDecision reports whether the journal has a decision card that no
// later entry of the same problem chose or dismissed (spec section 4.6).
func openDecision(entries []journal.Entry) bool {
	status := map[string]string{}
	for _, e := range entries {
		if e.Kind == journal.Decision && e.Decision != nil {
			status[e.Decision.Problem] = e.Decision.Status
		}
	}
	for _, s := range status {
		if s == "" || s == "proposed" {
			return true
		}
	}
	return false
}

// holdLabel is a hold reason without the words that every reason of its
// kind has: needs_input is "input", budget_exceeded "budget",
// waiting_dependency "dependency" (spec section 4.1).
func holdLabel(reason string) string {
	for _, affix := range []string{"needs_", "waiting_"} {
		reason = strings.TrimPrefix(reason, affix)
	}
	for _, affix := range []string{"_exceeded", "_exhausted"} {
		reason = strings.TrimSuffix(reason, affix)
	}
	return reason
}

// stageCells is the width of the stage bar: one cell per stage of the
// pipeline, from refine to merge.
const stageCells = 6

// stages are the cells of the stage bar a state has: the stages done, and
// the color of the current stage's cell ("" for none).
var stages = map[string]struct {
	done    int
	current Role
}{
	"new":               {0, RoleAccent},
	"ready":             {1, ""},
	"planning":          {1, RoleAccent},
	"in_progress":       {2, RoleAccent},
	"in_review":         {3, RoleReview},
	"awaiting_approval": {4, RoleWarn},
}

// stageBar shows how far the ticket is (spec section 10.0): "━" for the
// stages done (ok) and the current one, "─" for the stages to come, so that
// it reads without color too.
func (m Model) stageBar(state string, bg Role) string {
	st := stages[state]
	bar := m.st.on(RoleOK, bg).Render(strings.Repeat("━", st.done))
	todo := stageCells - st.done
	if st.current != "" {
		bar += m.st.on(st.current, bg).Render("━")
		todo--
	}
	return bar + m.st.on(RoleBorder, bg).Render(strings.Repeat("─", todo))
}

// age is a duration in its largest unit: 45s, 35m, 9h, 3d.
func age(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	case d >= time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	case d >= time.Minute:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	}
	return strconv.Itoa(int(d/time.Second)) + "s"
}

// pad cuts text to w columns, with "…" when it was longer, and fills it
// with spaces up to w.
func pad(text string, w int) string {
	if lipgloss.Width(text) > w {
		r := []rune(text)
		for lipgloss.Width(string(r)) > max(w-1, 0) {
			r = r[:len(r)-1]
		}
		text = string(r) + "…"
	}
	return text + strings.Repeat(" ", max(w-lipgloss.Width(text), 0))
}

// padLeft is pad with the text on the right.
func padLeft(text string, w int) string {
	if lipgloss.Width(text) >= w {
		return pad(text, w)
	}
	return strings.Repeat(" ", w-lipgloss.Width(text)) + text
}

// panel draws body in a rounded border w columns wide and h lines high,
// with title on the left of the top border and note on its right (spec
// section 10.0). The border of the focused panel is accent. The padding
// of the body lines in fill is on the surface, as the selected row.
func (m Model) panel(title, note string, body []string, w, h int, focused bool, fill fillRange) []string {
	s := m.st
	border, titleStyle := s.fg(RoleBorder), s.fg(RoleTextDim)
	if focused {
		border, titleStyle = s.fg(RoleAccent), s.fg(RoleAccent).Bold(true)
	}
	top := border.Render("╭─")
	used := 2
	if title != "" {
		top += s.space(1) + titleStyle.Render(title) + s.space(1)
		used += lipgloss.Width(title) + 2
	}
	tail := ""
	if note != "" {
		tail = s.space(1) + s.fg(RoleTextDim).Render(note) + s.space(1)
	}
	used += lipgloss.Width(tail) + 2
	top += border.Render(strings.Repeat("─", max(w-used, 0))) + tail + border.Render("─╮")
	out := []string{top}
	for i := range max(h-2, 0) {
		line := ""
		if i < len(body) {
			line = body[i]
		}
		// A table row wider than a narrow panel is cut at its border.
		line = s.r.NewStyle().MaxWidth(w - 4).Render(line)
		ps := fill.pad(s, i)
		out = append(out, border.Render("│")+ps.space(1)+line+ps.space(w-4-lipgloss.Width(line))+ps.space(1)+border.Render("│"))
	}
	return append(out, border.Render("╰"+strings.Repeat("─", max(w-2, 0))+"╯"))
}

// selectedRow is the index of the selected entry, or -1 without entries.
func (m Model) selectedRow(entries []entry) int {
	if len(entries) == 0 {
		return -1
	}
	return min(m.row, len(entries)-1)
}

// ticketsKey handles a key of the Tickets screen; ok reports whether the
// key was one. While the filter line is open, every key goes to it.
func (m Model) ticketsKey(msg tea.KeyMsg) (_ Model, ok bool) {
	if m.filtering {
		switch msg.Type {
		case tea.KeyEsc:
			m.filtering, m.filter = false, ""
		case tea.KeyEnter:
			m.filtering = false
		case tea.KeyBackspace:
			r := []rune(m.filter)
			m.filter = string(r[:max(len(r)-1, 0)])
		case tea.KeyRunes, tea.KeySpace:
			m.filter += string(msg.Runes)
		}
		m.row, m.previewTop = 0, 0
		return m, true
	}
	if m.opts.Width >= narrowWidth || m.fullPreview {
		page := max(m.bodyHeight()-len(m.failureLines())-2, 1)
		step := max(page/2, 1)
		switch msg.String() {
		case "ctrl+d":
			return m.scrollPreview(step), true
		case "ctrl+u":
			return m.scrollPreview(-step), true
		case "pgdown":
			return m.scrollPreview(page), true
		case "pgup":
			return m.scrollPreview(-page), true
		}
	}
	if m.fullPreview && m.opts.Width < narrowWidth {
		switch msg.String() {
		case "esc":
			m.fullPreview = false
			return m, true
		case "j", "down":
			return m.scrollPreview(1), true
		case "k", "up":
			return m.scrollPreview(-1), true
		}
		return m, false
	}
	switch msg.String() {
	case "enter":
		m.fullPreview = m.opts.Width < narrowWidth
	case "j", "down":
		m.row = max(min(m.row+1, len(m.entries())-1), 0)
		m.previewTop = 0
	case "k", "up":
		m.row = max(m.row-1, 0)
		m.previewTop = 0
	case "/":
		m.filtering = true
	case "s":
		m.sortBy = (m.sortBy + 1) % len(sortNames)
		m.previewTop = 0
	default:
		return m.ticketAction(msg.String())
	}
	return m, true
}

// ticketAction opens the prompt of the action that key starts on the
// selected ticket (spec section 10.4); ok reports whether key starts one.
func (m Model) ticketAction(key string) (_ Model, ok bool) {
	entries := m.entries()
	sel := m.selectedRow(entries)
	if sel < 0 {
		return m, false
	}
	r := entries[sel].row
	it := WaitingItem{Ticket: r.Ref, Title: r.Title}
	ref := ticketRef(r.Ref)
	ask := func(a DecisionAction, question string) *prompt {
		return &prompt{d: Decision{Action: a, Item: it}, question: question}
	}
	switch key {
	case "p":
		m.prompt = pausePrompt(it, r.Hold)
	case "r":
		m.prompt = ask(DecisionResume, "resume "+ref)
	case "t":
		m.prompt = ask(DecisionRetry, "retry the failed tasks of "+ref)
	case "x":
		m.prompt = ask(DecisionCancel, "cancel "+ref)
	case "o":
		return m.open(r.URL), true
	case "g":
		if r.DeliveryMode == "direct" {
			return m, true
		}
		return m.open(r.WorkState.PR), true
	case "d":
		if r.DeliveryMode == "direct" || r.WorkState.PR == "" {
			return m, true
		}
		return m.open(strings.TrimRight(r.WorkState.PR, "/") + "/files"), true
	default:
		return m, false
	}
	return m, true
}

// The orders of the table that s goes through.
const (
	sortPriority = iota
	sortAge
	sortSpend
)

// sortNames name the orders in the panel title; the default has none.
var sortNames = [...]string{sortPriority: "", sortAge: "by age", sortSpend: "by last activity"}

// compare orders two rows in the order of m.sortBy: by priority, then the
// oldest first (spec section 10.2); or the oldest first; or the highest
// spend first. The reference breaks ties, so that the order is stable.
func (m Model) compare(a, b TicketRow) int {
	byPriority := cmp.Compare(a.priority(), b.priority())
	byAge := cmp.Compare(b.Age, a.Age)
	ref := cmp.Compare(a.Ref, b.Ref)
	switch m.sortBy {
	case sortAge:
		return cmp.Or(byAge, byPriority, ref)
	case sortSpend:
		return cmp.Or(b.Updated.Compare(a.Updated), byPriority, byAge, ref)
	}
	return cmp.Or(byPriority, byAge, ref)
}

// matches reports whether the row's reference, title or state contains the
// filter text, in any case.
func (m Model) matches(r TicketRow) bool {
	f := strings.ToLower(m.filter)
	return strings.Contains(strings.ToLower(r.Ref), f) ||
		strings.Contains(strings.ToLower(r.Title), f) || strings.Contains(r.State, f)
}

// seg is text in a style: a part of a line that fit cuts.
type seg struct {
	style lipgloss.Style
	text  string
}

// fit joins the parts and cuts them at w columns, with "…" where it cut.
func fit(w int, parts ...seg) string {
	var b strings.Builder
	for _, p := range parts {
		if w <= 0 {
			break
		}
		if pw := lipgloss.Width(p.text); pw > w {
			b.WriteString(p.style.Render(pad(p.text, w)))
			break
		}
		b.WriteString(p.style.Render(p.text))
		w -= lipgloss.Width(p.text)
	}
	return b.String()
}

// workStateLabel is the width of the labels of the work state rows.
const workStateLabel = 17

// preview is the panel of the selected ticket (spec section 10.2): its
// links, branch, work state and journal, the newest entry first.
func (m Model) preview(e entry, w, h int) []string {
	body, note := m.previewContent(e, w)
	top := 0
	if m.previewRef == e.row.Ref {
		top = min(m.previewTop, max(len(body)-max(h-2, 0), 0))
	}
	return m.panel(ticketRef(e.row.Ref), note, body[top:], w, h, false, fillRange{})
}

// scrollPreview moves within the selected ticket without moving the table row.
func (m Model) scrollPreview(delta int) Model {
	entries := m.entries()
	sel := m.selectedRow(entries)
	if sel < 0 {
		return m
	}
	e := entries[sel]
	if m.previewRef != e.row.Ref {
		m.previewRef, m.previewTop = e.row.Ref, 0
	}
	w := m.opts.Width * 5 / 16
	if m.opts.Width < narrowWidth {
		w = m.opts.Width - 4
	}
	body, _ := m.previewContent(e, w)
	bottom := max(len(body)-max(m.bodyHeight()-len(m.failureLines())-2, 0), 0)
	m.previewTop = min(max(min(m.previewTop, bottom)+delta, 0), bottom)
	return m
}

// previewContent is the complete content of the ticket preview before scrolling.
func (m Model) previewContent(e entry, w int) ([]string, string) {
	s := m.st
	r := e.row
	inner := w - 4
	dim, text, accent := s.fg(RoleTextDim), s.fg(RoleText), s.fg(RoleAccent)
	budget := "$—"
	if r.Budget > 0 {
		budget = "$" + money(r.Budget)
	}
	note := r.priority() + " · size " + cmp.Or(r.Size, "—") + " · $" + strconv.FormatFloat(r.Spent, 'f', 2, 64) + " / " + budget

	body := m.wrapSegments(inner, seg{text.Bold(true), r.Title})
	for _, it := range m.waiting() {
		if it.Ticket == r.Ref && actionable(it) {
			body = append(body, dim.Bold(true).Render("PENDING · "+age(it.Age)))
			switch it.Kind {
			case WaitingPullRequest:
				body = append(body, dim.Bold(true).Render("PULL REQUEST"))
				body = append(body, s.markdown(cmp.Or(it.PR, "unknown"), inner)...)
				body = append(body, dim.Bold(true).Render("AUTO-MERGE"))
				body = append(body, m.wrapSegments(inner, seg{text, cmp.Or(it.Refusal, "unknown")})...)
			case WaitingHold:
				body = append(body, dim.Bold(true).Render("HOLD"))
				body = append(body, m.wrapSegments(inner, seg{text, it.Hold + ": " + core.HoldText(it.Hold)})...)
				body = append(body, dim.Bold(true).Render("LIFT WITH"))
				for _, command := range liftCommands(it) {
					body = append(body, m.wrapSegments(inner, seg{text, command})...)
				}
			default:
				label := "QUESTION"
				if it.Spec {
					label = "SPEC CHANGE"
				}
				body = append(body, dim.Bold(true).Render(label))
				body = append(body, s.markdown(it.Text, inner)...)
			}
		}
	}
	var links []seg
	if e.parent == "" {
		for _, parent := range m.status().Tickets {
			if slices.Contains(parent.Children, r.Ref) {
				e.parent = parent.Ref
				break
			}
		}
	}
	activity := "unknown"
	if !r.Updated.IsZero() {
		activity = r.Updated.UTC().Format(time.RFC3339)
	}
	body = append(body, fit(inner, seg{dim, "Last activity "}, seg{text, activity}))
	operation := "unknown"
	elapsed := "unknown"
	for _, slot := range m.opts.Agents.Slots {
		if slot.Run != nil && slot.Run.Ref == r.Ref {
			operation = slot.Profile + " · " + slot.Run.Stage + " · " + cmp.Or(slot.Run.Detail, "unknown")
			if slot.Run.Lease > 0 && !slot.Run.LeaseUntil.IsZero() {
				remaining := max(slot.Run.LeaseUntil.Sub(m.now()), 0)
				cells := min(int(remaining*8/slot.Run.Lease), 8)
				body = append(body, dim.Render("Lease "+strings.Repeat("━", cells)+strings.Repeat("─", 8-cells)))
			}
			if !slot.Run.Started.IsZero() {
				elapsed = age(max(m.now().Sub(slot.Run.Started), 0))
			}
		}
	}
	body = append(body, m.wrapSegments(inner, seg{dim, "Operation "}, seg{text, operation})...)
	body = append(body, fit(inner, seg{dim, "Elapsed "}, seg{text, elapsed}))
	if r.DeliveryMode != "" {
		body = append(body, fit(inner, seg{dim, "Delivery "}, seg{text, r.DeliveryMode}))
	}
	if r.TargetBranch != "" {
		body = append(body, m.wrapSegments(inner, seg{dim, "Target "}, seg{text, r.TargetBranch})...)
	}
	if waiting := r.waitingSummary(m.waiting()); waiting != "" && waiting != "-" {
		body = append(body, m.wrapSegments(inner, seg{dim, "Waiting "}, seg{text, waiting})...)
	}
	if r.Hold != "" {
		body = append(body, fit(inner, seg{dim, "Hold "}, seg{text, r.Hold}))
	}
	if len(r.Children) > 0 {
		body = append(body, fit(inner, seg{text, fmt.Sprintf("%d/%d children done", r.CompletedChildren, len(r.Children))}))
		body = append(body, m.wrapSegments(inner, seg{dim, "Children "}, seg{accent, strings.Join(r.Children, ", ")})...)
	}
	if e.parent != "" {
		links = append(links, seg{dim, "parent "}, seg{accent, ticketRef(e.parent)})
	}
	if len(r.Needs) > 0 {
		if len(links) > 0 {
			links = append(links, seg{dim, " · "})
		}
		needs := make([]string, len(r.Needs))
		for i, n := range r.Needs {
			needs[i] = ticketRef(n)
		}
		links = append(links, seg{dim, "needs "}, seg{accent, strings.Join(needs, ", ")})
	}
	if len(links) > 0 {
		body = append(body, fit(inner, links...))
	}
	if r.WorkState.Branch != "" {
		body = append(body, fit(inner, seg{dim, "branch "}, seg{text, r.WorkState.Branch}))
	}
	if r.URL != "" {
		body = append(body, m.wrapSegments(inner, seg{dim, "Tracker "}, seg{accent, r.URL})...)
	}
	if m.contentRef == r.Ref && m.contentOK {
		body = append(body, "", dim.Bold(true).Render("TICKET CONTENT"))
		if m.content == "" {
			body = append(body, dim.Render("Tracker description is empty"))
		} else {
			body = append(body, s.description(m.content, inner)...)
		}
	} else {
		body = append(body, dim.Render("Description unavailable"), dim.Render("Acceptance criteria unavailable"))
	}

	ws := r.WorkState
	stage := ws.Stage
	if ws.Hold != "" {
		stage += " (hold: " + ws.Hold + ")"
	}
	body = append(body, "", dim.Bold(true).Render("WORK STATE"))
	for _, row := range [][2]string{
		{"Stage", stage}, {"Branch", ws.Branch}, {"PR", ws.PR}, {"Last checkpoint", ws.LastCheckpoint},
		{"Open questions", strings.Join(ws.OpenQuestions, "; ")}, {"Next step", cmp.Or(ws.Next, "unknown")},
	} {
		label := pad(row[0], workStateLabel)
		if inner <= workStateLabel {
			body = append(body, m.wrapSegments(inner, seg{dim, row[0]})...)
			label = ""
		}
		for _, line := range m.wrapSegments(inner-len(label), seg{text, cmp.Or(row[1], "—")}) {
			body = append(body, dim.Render(label)+line)
			label = strings.Repeat(" ", len(label))
		}
	}

	// The latest plan replaces earlier plans (spec section 10.2).
	for i := len(r.Journal) - 1; i >= 0; i-- {
		p := r.Journal[i].Plan
		if r.Journal[i].Kind != journal.Plan || p == nil {
			continue
		}
		body = append(body, "", dim.Bold(true).Render("PLAN"))
		body = append(body, m.wrapSegments(inner, seg{text, p.Summary})...)
		for i, slice := range p.Slices {
			body = append(body, m.wrapSegments(inner, seg{text, fmt.Sprintf("%d. %s", i+1, slice)})...)
		}
		for _, seam := range p.Seams {
			body = append(body, m.wrapSegments(inner, seg{dim, "Seam "}, seg{text, seam})...)
		}
		break
	}
	for i := len(r.Journal) - 1; i >= 0; i-- {
		cp := r.Journal[i].Checkpoint
		if r.Journal[i].Kind != journal.Checkpoint || cp == nil {
			continue
		}
		body = append(body, "", dim.Bold(true).Render("CHECKPOINT EVIDENCE"))
		body = append(body, m.wrapSegments(inner, seg{text, cp.Done})...)
		body = append(body, m.wrapSegments(inner, seg{dim, "Commit "}, seg{text, cmp.Or(cp.Commit, "unknown")})...)
		for _, file := range cp.Files {
			body = append(body, m.wrapSegments(inner, seg{dim, "File "}, seg{text, file})...)
		}
		for _, name := range slices.Sorted(maps.Keys(cp.Checks)) {
			body = append(body, m.wrapSegments(inner, seg{text, name + ": " + cp.Checks[name]})...)
		}
		break
	}
	for i := len(r.Journal) - 1; i >= 0; i-- {
		review := r.Journal[i].Review
		if r.Journal[i].Kind != journal.Review || review == nil {
			continue
		}
		body = append(body, "", dim.Bold(true).Render("REVIEW · "+review.Verdict))
		body = append(body, m.wrapSegments(inner, seg{text, review.Summary})...)
		for _, finding := range review.Findings {
			body = append(body, m.wrapSegments(inner, seg{text, finding})...)
		}
		break
	}
	body = append(body, "", dim.Bold(true).Render("RUN HISTORY [R]"))
	if m.runsOpen {
		for i, run := range r.Runs {
			elapsed := "unknown"
			if !run.Started.IsZero() {
				end := run.Ended
				if end.IsZero() && run.State == "running" {
					end = m.now()
				}
				if !end.IsZero() {
					elapsed = age(end.Sub(run.Started))
				}
			}
			mark := "  "
			if i == min(m.runSelection, len(r.Runs)-1) {
				mark = "> "
			}
			body = append(body, m.wrapSegments(inner, seg{text, fmt.Sprintf("%s%s %s %s · $%.2f · elapsed %s · tokens %d in / %d out", mark, run.ID, run.Profile, run.State, run.Cost, elapsed, run.InputTokens, run.OutputTokens)})...)
		}
	}
	body = append(body, "", dim.Bold(true).Render("PREVIOUS ANSWERS [A]"))
	if m.answersOpen {
		var answers []journal.Entry
		for _, entry := range r.Journal {
			if entry.Kind == journal.Answer {
				answers = append(answers, entry)
			}
		}
		body = append(body, m.timeline(answers, inner)...)
	}
	body = append(body, "", dim.Bold(true).Render("JOURNAL [J]"))
	if !m.journalClosed {
		body = append(body, m.timeline(r.Journal, inner)...)
	}
	return body, note
}

// timeline is the journal as the preview shows it, the newest entry first:
// the time, a sign in the color of the entry's kind, the kind and its text.
// An answer shows under its question, a choice under its decision.
func (m Model) timeline(entries []journal.Entry, w int) []string {
	s := m.st
	dim := s.fg(RoleTextDim)
	answers := map[string]journal.Entry{}
	asked := map[string]bool{}
	for _, e := range entries {
		switch e.Kind {
		case journal.Answer:
			answers[e.ID] = e
		case journal.Question:
			asked[e.ID] = true
		}
	}
	var out []string
	for _, e := range slices.Backward(entries) {
		if e.Kind == journal.Answer && asked[e.ID] {
			continue
		}
		label, text, role := entryText(e)
		line := []seg{{dim, e.At.UTC().Format("15:04") + " "}, {s.fg(role), "●"}, {dim, " "}}
		if label != "" {
			line = append(line, seg{s.fg(RoleText).Bold(true), label + " "})
		}
		out = append(out, m.wrapSegments(w, append(line, seg{s.fg(RoleText), text})...)...)
		under := ""
		if a, ok := answers[e.ID]; ok && e.Kind == journal.Question {
			under = "answer: " + a.Text + " · " + actorName(a.Actor)
		}
		if e.Kind == journal.Decision && e.Decision != nil {
			under = choice(*e.Decision)
		}
		if under != "" {
			out = append(out, m.wrapSegments(w, seg{dim, "      │ " + under})...)
		}
	}
	return out
}

// wrapSegments keeps the styles and line breaks while wrapping to the panel width.
func (m Model) wrapSegments(w int, parts ...seg) []string {
	var text strings.Builder
	for _, p := range parts {
		text.WriteString(p.style.Render(p.text))
	}
	return strings.Split(m.st.r.NewStyle().Width(max(w, 1)).Render(text.String()), "\n")
}

// shortCommit is the first 7 characters of a commit, as git shows it.
func shortCommit(c string) string {
	return c[:min(len(c), 7)]
}

// entryText is the label, the text and the color role of the sign of a
// journal entry (spec section 10.5: ok checkpoint, warn decision, info
// question, note assumption, review transition and review).
func entryText(e journal.Entry) (label, text string, role Role) {
	switch {
	case e.Kind == journal.Checkpoint && e.Checkpoint != nil:
		c := e.Checkpoint
		text, role = c.Done, RoleOK
		if c.Commit != "" {
			text += " · " + shortCommit(c.Commit)
		}
		if c.Red {
			text, role = text+", red", RoleErr
		}
		return "checkpoint", text, role
	case e.Kind == journal.Decision && e.Decision != nil:
		return "decision", e.Decision.Problem, RoleWarn
	case e.Kind == journal.Plan && e.Plan != nil:
		return "plan", strconv.Itoa(len(e.Plan.Slices)) + " slices · " + strconv.Itoa(len(e.Plan.Seams)) + " seams", RoleReview
	case e.Kind == journal.Review && e.Review != nil:
		return "review", e.Review.Verdict, RoleReview
	case e.Kind == journal.Transition && e.Transition != nil:
		t := e.Transition
		text = t.From + " → " + t.To
		if t.Hold != "" {
			text += " · hold " + t.Hold
		}
		return "", text, RoleReview
	case e.Kind == journal.CI && e.CI != nil:
		return "ci", e.CI.Check + " · " + shortCommit(e.CI.Commit), RoleErr
	case e.Kind == journal.Question || e.Kind == journal.Answer || e.Kind == journal.Comment:
		return string(e.Kind), e.Text, RoleInfo
	case e.Kind == journal.Assumption || e.Kind == journal.Size || e.Kind == journal.FindingReply:
		return string(e.Kind), e.Text, RoleNote
	}
	return string(e.Kind), e.Text, RoleTextDim
}

// choice is what became of a decision card: the option chosen and by
// whom, or its status.
func choice(d journal.DecisionEntry) string {
	if d.Chosen == "" {
		return d.Status + ", recommends " + d.Recommended
	}
	gist := ""
	for _, o := range d.Options {
		if o.Letter == d.Chosen {
			gist = ": " + o.Gist
		}
	}
	return "chosen " + d.Chosen + gist + " · " + actorName(d.ChosenBy)
}

// ticketRef is the short ticket reference of docs/tui/tickets.png:
// "gh:acme/service#211" is "service#211".
func ticketRef(ref string) string {
	_, rest, ok := strings.Cut(ref, ":")
	if !ok {
		return ref
	}
	if i := strings.LastIndex(rest, "/"); i >= 0 {
		return rest[i+1:]
	}
	return rest
}

// actorName is the actor without its kind: "agent:implementer-1" is
// "implementer-1", "human:alex" is "alex".
func actorName(actor string) string {
	if _, name, ok := strings.Cut(actor, ":"); ok {
		return name
	}
	return actor
}
