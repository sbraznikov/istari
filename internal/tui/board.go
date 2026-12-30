package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// boardBody groups tickets by state. Holds do not change their column
// (spec sections 4.1 and 10.1).
func (m Model) boardBody(height int) []string {
	if m.log != nil {
		return m.logPanel(height)
	}
	if m.fullPreview {
		rows := m.boardRows()
		if len(rows) > 0 {
			e := entry{row: rows[min(m.row, len(rows)-1)]}
			w, h := m.detailSize(height)
			detail := m.preview(e, w, h)
			if w == m.opts.Width {
				return detail
			}
			m.fullPreview = false
			board := m.boardBody(height)
			for len(board) < height {
				board = append(board, "")
			}
			left, top := (m.opts.Width-w)/2, (height-h)/2
			for i, line := range detail {
				base := m.st.fit(board[top+i], m.opts.Width)
				board[top+i] = m.st.fit(ansi.Cut(base, 0, left), left) + line + m.st.fit(ansi.Cut(base, left+w, m.opts.Width), m.opts.Width-left-w)
			}
			return board
		}
	}
	return m.drawBoard(height, nil)
}

// cardHit maps a visible card to its ticket, including the frame and padding.
type cardHit struct {
	left, right, top, bottom, index int
	ref                             string
}

type boardBlock struct {
	lines []string
	ref   string
	index int
}

// drawBoard uses the same geometry for rendering and mouse selection.
func (m Model) drawBoard(height int, hits *[]cardHit) []string {
	groups := m.boardGroups()
	count := 0
	for _, g := range groups {
		if !g.collapsed {
			count += len(g.rows)
		}
	}
	m.row = min(m.row, max(0, count-1))
	wide := m.wideBoard()
	width := max(m.opts.Width, 1)
	available := height
	panelWidth := m.boardPanelWidth()
	compact := panelWidth < 26 || height < 9
	inset := 2
	if compact {
		inset = 0
	}
	if wide {
		width = panelWidth - 2*inset
		available -= len(groups) - stageCount + 1
		if !compact {
			available--
		}
		available = max(0, available)
	}
	index := 0
	var blocks []boardBlock
	var panels [][]string
	for col, group := range groups {
		mark := "− "
		if group.collapsed {
			mark = "+ "
		}
		role := RoleOK
		for _, state := range stateRoles {
			if state.state == group.state {
				role = state.role
			}
		}
		heading := m.st.fg(role).Bold(true).Render(fmt.Sprintf("%s%s (%d)", mark, group.name, len(group.rows)))
		panel := wide && col < stageCount
		if !panel {
			blocks = append(blocks, boardBlock{lines: []string{heading}})
		}
		focused := false
		if !group.collapsed {
			for _, row := range group.rows {
				selected := index == m.row
				focused = focused || selected
				blocks = append(blocks, boardBlock{lines: m.ticketCard(row, width, role, selected), ref: row.Ref, index: index})
				index++
			}
		}
		if panel {
			body := m.visibleBlocks(blocks, available, width, col*(panelWidth+1)+inset, 1, hits)
			if compact {
				if focused {
					role = RoleAccent
				}
				title := stageHeading(group, width)
				lines := []string{m.st.fg(role).Bold(true).Render(pad(title, width))}
				for i := range available {
					line := ""
					if i < len(body) {
						line = body[i]
					}
					lines = append(lines, m.st.fit(line, width))
				}
				panels = append(panels, lines)
			} else {
				panels = append(panels, m.panel(heading, "", body, panelWidth, available+2, focused, fillRange{}))
			}
			blocks = nil
		}
	}
	if !wide {
		return m.visibleBlocks(blocks, height, width, 0, 0, hits)
	}
	var out []string
	for y := range len(panels[0]) {
		var parts []string
		for _, panel := range panels {
			parts = append(parts, panel[y])
		}
		out = append(out, strings.Join(parts, m.st.space(1)))
	}
	for _, block := range blocks {
		out = append(out, block.lines...)
	}
	return out[:min(len(out), max(height, 0))]
}

// visibleBlocks scrolls by whole cards. A card taller than the viewport
// keeps its reference visible so the operator can open the full detail.
func (m Model) visibleBlocks(blocks []boardBlock, height, width, x, y int, hits *[]cardHit) []string {
	start, used := 0, 0
	for i, b := range blocks {
		used += len(b.lines)
		if i > 0 && b.ref != "" && blocks[i-1].ref != "" {
			used++
		}
		if b.ref != "" && b.index == m.row {
			for start < i && used > height {
				used -= len(blocks[start].lines)
				if blocks[start].ref != "" && blocks[start+1].ref != "" {
					used--
				}
				start++
			}
			break
		}
	}
	var out []string
	for i, b := range blocks[start:] {
		gap := i > 0 && b.ref != "" && blocks[start+i-1].ref != ""
		if gap {
			out = append(out, "")
		}
		room := height - len(out)
		if room <= 0 || len(b.lines) > room && len(out) > 0 {
			break
		}
		lines := b.lines
		if len(lines) > room {
			if room < 3 && len(lines) > 1 {
				lines = lines[1:]
			}
			lines = lines[:room]
		}
		if hits != nil && b.ref != "" {
			*hits = append(*hits, cardHit{x, x + width, y + len(out), y + len(out) + len(lines), b.index, b.ref})
		}
		out = append(out, lines...)
	}
	return out[:min(len(out), max(height, 0))]
}

// stageHeading keeps a distinct label for each column on small screens.
func stageHeading(group boardGroup, width int) string {
	name := group.name
	count := fmt.Sprintf(" (%d)", len(group.rows))
	if len(name)+len(count) > width {
		switch group.state {
		case "planning":
			name = "Plan"
		case "in_progress":
			name = "Impl"
		case "in_review":
			name = "Rev"
		case "awaiting_approval":
			name = "Del"
		}
	}
	if len(name)+len(count) <= width {
		return name + count
	}
	return name[:min(width, len(name))]
}

func (m Model) ticketCard(row TicketRow, width int, role Role, selected bool) []string {
	margin := " "
	if width < 20 {
		margin = ""
	}
	inner := max(width-2-2*len(margin), 1)
	mark := ""
	if selected {
		role = RoleAccent
		mark = "> "
	}
	border := m.st.fg(role)
	edge := border.Render("│")
	rule := strings.Repeat("─", max(width-2, 0))
	out := []string{border.Render("╭" + rule + "╮")}
	add := func(fg Role, value string, bold bool) {
		content := m.st.on(fg, RoleSurface).Bold(bold).Render(margin + pad(cardSummary(value, inner), inner) + margin)
		out = append(out, edge+content+edge)
	}
	ref := ticketRef(row.Ref)
	if lipgloss.Width(mark+ref+" "+row.priority()) > inner {
		if i := strings.LastIndex(ref, "#"); i >= 0 {
			ref = ref[i:]
		}
	}
	label := mark + ref
	if lipgloss.Width(label+" "+row.priority()) <= inner {
		label += " " + row.priority()
	}
	add(RoleText, label, true)
	if row.Title != "" {
		title := strings.Join(strings.Fields(ansi.Strip(row.Title)), " ")
		parts := strings.SplitN(ansi.Hardwrap(ansi.Wordwrap(title, inner, ""), inner, false), "\n", 3)
		add(RoleText, parts[0], false)
		if len(parts) > 1 {
			if len(parts) > 2 {
				parts[1] += "…"
			}
			add(RoleText, parts[1], false)
		}
	}
	status := age(row.Age)
	waiting := row.waitingSummary(m.status().Waiting)
	running := false
	for _, slot := range m.opts.Agents.Slots {
		if slot.Run == nil || slot.Run.Ref != row.Ref {
			continue
		}
		running = true
		line := "● " + status
		if slot.Profile != "" {
			if lipgloss.Width(line+" · "+slot.Profile) <= inner {
				line += " · " + slot.Profile
			} else {
				add(RoleOK, line, false)
				line = slot.Profile
			}
		}
		add(RoleOK, line, false)
		if detail := strings.TrimSpace(slot.Run.Detail); detail != "" {
			if strings.HasPrefix(waiting, detail+" ") || waiting == detail {
				detail, waiting = waiting, ""
			}
			add(RoleTextDim, detail, false)
		}
		if strings.HasPrefix(waiting, "agent: "+slot.Profile+" (") {
			waiting = ""
		}
	}
	hold := row.Hold
	if hold != "" {
		prefix := "hold: " + hold
		if waiting == prefix {
			waiting = ""
		} else if hold == "waiting_dependency" && strings.HasPrefix(waiting, prefix+" (") && strings.HasSuffix(waiting, ")") {
			hold = "Needs " + strings.TrimSuffix(strings.TrimPrefix(waiting, prefix+" ("), ")")
			waiting = ""
		}
	}
	fg := RoleWarn
	if hold == "budget_exceeded" || hold == "attempts_exhausted" {
		fg = RoleErr
	}
	if hold != "" && !running && lipgloss.Width(status+" · ◐ "+hold) <= inner {
		add(fg, status+" · ◐ "+hold, false)
	} else {
		if !running {
			add(RoleTextDim, status, false)
		}
		if hold != "" {
			add(fg, "◐ "+hold, false)
		}
	}
	if len(row.Children) > 0 {
		add(RoleTextDim, fmt.Sprintf("%d/%d children done", row.CompletedChildren, len(row.Children)), false)
	}
	if waiting != "" && waiting != "-" {
		add(RoleTextDim, waiting, false)
	}
	for _, item := range m.status().Waiting {
		if item.Ticket != row.Ref || !actionable(item) {
			continue
		}
		label := questionPreview(item.Text)
		switch item.Kind {
		case WaitingDirect:
			label = "Direct approval · " + item.DirectTarget
		case WaitingPullRequest:
			label = "Approval"
		}
		suffix := " · " + age(item.Age)
		add(RoleWarn, "? "+cardSummary(strings.TrimSpace(label), inner-2-lipgloss.Width(suffix))+suffix, false)
	}
	out = append(out, border.Render("╰"+rule+"╯"))
	if width < 3 {
		return []string{m.st.fg(role).Render(pad(mark+ref, width))}
	}
	return out
}

// questionPreview keeps checkpoint evidence in detail. A card has room
// for the question that follows the evidence.
func questionPreview(text string) string {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "Checkpoint ") {
		return text
	}
	for _, sentence := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		before, _, found := strings.Cut(sentence, "?")
		if !found {
			continue
		}
		if i := strings.LastIndex(before, ". "); i >= 0 {
			before = before[i+2:]
		}
		if question := strings.TrimSpace(before); question != "" && !strings.HasPrefix(question, "Checkpoint ") {
			return question + "?"
		}
	}
	return "Decision required"
}

func (m Model) detailSize(height int) (int, int) {
	if m.opts.Width < 100 || height < 8 {
		return m.opts.Width, height
	}
	return m.opts.Width * 85 / 100, height * 85 / 100
}

const stageCount = 4

func (m Model) boardPanelWidth() int {
	return (m.opts.Width - stageCount + 1) / stageCount
}

func (m Model) wideBoard() bool {
	return m.opts.Width >= 7 && !m.doneOpen && !m.history && !m.needsOnly && m.filter == ""
}

func (m Model) boardRows() []TicketRow {
	var rows []TicketRow
	for _, group := range m.boardGroups() {
		if !group.collapsed {
			rows = append(rows, group.rows...)
		}
	}
	return rows
}

type boardGroup struct {
	name, state string
	rows        []TicketRow
	collapsed   bool
}

func (m Model) boardGroups() []boardGroup {
	groups := []boardGroup{
		{name: "Planning", state: "planning"}, {name: "Implementation", state: "in_progress"},
		{name: "Review", state: "in_review"}, {name: "Delivery", state: "awaiting_approval"},
		{name: "Done", state: "done"},
	}
	if m.needsOnly || m.filter != "" {
		name := "Search results"
		if m.needsOnly {
			name = "Needs You"
		}
		groups = append([]boardGroup{{name: name, state: "pending"}}, groups...)
	}
	if m.history {
		groups = append(groups, boardGroup{name: "Canceled", state: "canceled"})
	}
	seen := map[string]bool{}
	needs := m.needsYou()
	for _, row := range m.status().Tickets {
		if seen[row.Ref] || !m.boardMatches(row) || m.needsOnly && !needs[row.Ref] {
			continue
		}
		if row.State == "done" && !m.history && !row.Completed.IsZero() && row.Completed.UTC().Format("2006-01-02") != m.now().UTC().Format("2006-01-02") {
			continue
		}
		seen[row.Ref] = true
		for i := range groups {
			if groups[i].state == row.State || groups[i].state == "pending" && (row.State == "new" || row.State == "ready") {
				groups[i].rows = append(groups[i].rows, row)
				break
			}
		}
	}
	for i := range groups {
		g := &groups[i]
		g.collapsed = !m.needsOnly && g.state == "done" && !m.doneOpen && !m.history
		slices.SortFunc(g.rows, func(a, b TicketRow) int {
			if running := m.hasRun(a.Ref); running != m.hasRun(b.Ref) {
				if running {
					return -1
				}
				return 1
			}
			return m.compare(a, b)
		})
	}
	return groups
}

// columnRow skips empty and collapsed groups in the current filter (spec section 10.1).
func (m Model) columnRow(backward bool) int {
	var starts []int
	current, count := 0, 0
	for _, group := range m.boardGroups() {
		if group.collapsed || len(group.rows) == 0 {
			continue
		}
		if count <= m.row {
			current = len(starts)
		}
		starts = append(starts, count)
		count += len(group.rows)
	}
	if len(starts) < 2 {
		return m.row
	}
	if backward {
		return starts[(current+len(starts)-1)%len(starts)]
	}
	return starts[(current+1)%len(starts)]
}

func (m Model) boardKey(msg tea.KeyMsg) (Model, bool) {
	if m.log != nil {
		return m.logKey(msg)
	}
	if msg.Type == tea.KeyTab || msg.Type == tea.KeyShiftTab {
		if !m.fullPreview {
			m.row = m.columnRow(msg.Type == tea.KeyShiftTab)
		}
		return m, true
	}
	rows := m.boardRows()
	bottom := 0
	if m.fullPreview {
		width, height := m.detailSize(m.bodyHeight() - len(m.failureLines()))
		page := max(height-2, 1)
		if len(rows) > 0 {
			body, _, history := m.previewContent(entry{row: rows[min(m.row, len(rows)-1)]}, width)
			bottom = previewBottom(len(body), max(height-2, 0), history)
			m.previewTop = min(m.previewTop, bottom)
		}
		switch msg.String() {
		case "R":
			m.runsOpen = !m.runsOpen
			m.journalOpen, m.answersOpen, m.previewTop = false, false, 0
			return m, true
		case "[", "]":
			if len(rows) > 0 {
				step := 1
				if msg.String() == "[" {
					step = -1
				}
				m.runSelection = max(0, min(m.runSelection+step, len(rows[min(m.row, len(rows)-1)].recordedRuns())-1))
			}
			return m, true
		case "J":
			m.journalOpen = !m.journalOpen
			m.answersOpen, m.runsOpen, m.previewTop = false, false, 0
			return m, true
		case "A":
			m.answersOpen = !m.answersOpen
			m.journalOpen, m.runsOpen, m.previewTop = false, false, 0
			return m, true
		case "ctrl+d":
			m.previewTop = min(m.previewTop+max(page/2, 1), bottom)
			return m, true
		case "ctrl+u":
			m.previewTop = max(m.previewTop-max(page/2, 1), 0)
			return m, true
		case "pgdown":
			m.previewTop = min(m.previewTop+page, bottom)
			return m, true
		case "pgup":
			m.previewTop = max(m.previewTop-page, 0)
			return m, true
		}
	}
	if msg.String() == "S" && len(rows) > 0 {
		ref := rows[min(m.row, len(rows)-1)].Ref
		for _, slot := range m.opts.Agents.Slots {
			if slot.Run != nil && slot.Run.Ref == ref {
				m.prompt = &prompt{d: Decision{Action: DecisionStop, Item: WaitingItem{Ticket: ref}, Run: slot.Run.ID}, question: "stop the run " + slot.Run.ID + " of " + ticketRef(ref)}
				return m, true
			}
		}
		return m, true
	}
	if m.fullPreview && msg.String() == "l" && len(rows) > 0 {
		runs := rows[min(m.row, len(rows)-1)].recordedRuns()
		if len(runs) > 0 && m.runsOpen {
			return m.openLog(runs[min(m.runSelection, len(runs)-1)].ID), true
		}
		ref := rows[min(m.row, len(rows)-1)].Ref
		for _, slot := range m.opts.Agents.Slots {
			if slot.Run != nil && slot.Run.Ref == ref {
				return m.openLog(slot.Run.ID), true
			}
		}
		if len(runs) > 0 {
			return m.openLog(runs[len(runs)-1].ID), true
		}
		return m, true
	}
	switch msg.String() {
	case "1", "2", "3":
	case "j", "down", "l", "right":
		if m.fullPreview {
			m.previewTop = min(m.previewTop+1, bottom)
		} else {
			m.row = min(m.row+1, max(len(rows)-1, 0))
		}
	case "k", "up", "h", "left":
		if m.fullPreview {
			m.previewTop = max(m.previewTop-1, 0)
		} else {
			m.row = max(m.row-1, 0)
		}
	case "enter":
		if len(rows) > 0 {
			m = m.openBoardDetail(rows[min(m.row, len(rows)-1)].Ref)
		}
	case "esc":
		m.fullPreview = false
	case "s":
		m.sortBy = (m.sortBy + 1) % len(sortNames)
	default:
		if len(rows) == 0 {
			return m, false
		}
		r := rows[min(m.row, len(rows)-1)]
		pending := false
		for _, it := range m.waiting() {
			if it.Ticket != r.Ref {
				continue
			}
			pending = true
			if it.Kind == WaitingPullRequest && it.Gate == "" {
				if msg.String() == "a" || msg.String() == "r" {
					m.refusal = "the pull request is approved already; it waits for the merge"
					return m, true
				}
				continue
			}
			if p := actionPrompt(it, msg.String()); p != nil {
				m.prompt = p
				return m, true
			}
		}
		if pending && slices.Contains([]string{"a", "r", "u", "U", "t", "b"}, msg.String()) {
			return m, true
		}
		if r.Hold != "" && slices.Contains([]string{"u", "U", "b"}, msg.String()) {
			item := WaitingItem{Kind: WaitingHold, Ticket: r.Ref, Title: r.Title, Hold: r.Hold}
			if p := actionPrompt(item, msg.String()); p != nil {
				m.prompt = p
				return m, true
			}
		}
		entries := m.entries()
		for i, e := range entries {
			if e.row.Ref == r.Ref {
				selected := m.row
				m.row = i
				next, ok := m.ticketAction(msg.String())
				next.row = selected
				return next, ok
			}
		}
		return m, false
	}
	return m, true
}

func (m Model) openBoardDetail(ref string) Model {
	m.fullPreview = true
	m.previewRef, m.previewTop = ref, 0
	m.runSelection = 0
	m.journalOpen, m.answersOpen, m.runsOpen = false, false, false
	return m
}

// needsYou counts tickets, not the questions on each ticket (spec 10.3).
func (m Model) needsYou() map[string]bool {
	out := map[string]bool{}
	for _, item := range m.status().Waiting {
		if actionable(item) {
			out[item.Ticket] = true
		}
	}
	return out
}

func actionable(item WaitingItem) bool {
	if item.Kind == WaitingHold && (item.Hold == "paused" || item.Hold == "waiting_dependency") {
		return false
	}
	return item.Kind != WaitingPullRequest || item.Gate != ""
}

func (m Model) hasRun(ref string) bool {
	for _, slot := range m.opts.Agents.Slots {
		if slot.Run != nil && slot.Run.Ref == ref {
			return true
		}
	}
	return false
}

func (m Model) boardMatches(row TicketRow) bool {
	if !m.matches(row) {
		return false
	}
	switch m.boardFilter {
	case 1:
		return m.hasRun(row.Ref)
	case 3:
		return m.blocked(row)
	case 4:
		return row.Hold == "paused"
	}
	return true
}

// blocked includes dependencies whose unfinished state is in the feed.
// An unknown dependency does not establish a blocker (spec section 10.1).
func (m Model) blocked(row TicketRow) bool {
	if row.State == "done" || row.State == "canceled" {
		return false
	}
	if row.Hold != "" && row.Hold != "paused" {
		return true
	}
	for _, ref := range row.Needs {
		if row.State != "awaiting_approval" && slices.Contains(row.Soft, ref) {
			continue
		}
		for _, project := range m.opts.Projects {
			for _, dependency := range project.Tickets {
				if dependency.Ref == ref && dependency.State != "done" {
					return true
				}
			}
		}
	}
	return false
}

// cardSummary keeps one line on the board. Ticket detail retains the full text
// (spec section 10.3).
func cardSummary(text string, width int) string {
	if width <= 0 {
		return ""
	}
	text = strings.TrimRight(ansi.Strip(text), " \t\r\n")
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		text = strings.TrimRight(text[:i], " \t") + "…"
	}
	return ansi.Truncate(strings.ReplaceAll(text, "\t", " "), width, "…")
}

// waitingSummary keeps the first line from the daemon only when the full
// question is absent from the ticket's pending items (spec section 10.3).
func (r TicketRow) waitingSummary(items []WaitingItem) string {
	const prefix = "hold: needs_input ("
	if r.Hold != "needs_input" || !strings.HasPrefix(r.Waiting, prefix) || !strings.HasSuffix(r.Waiting, ")") {
		return r.Waiting
	}
	question := strings.TrimSuffix(strings.TrimPrefix(r.Waiting, prefix), ")")
	for _, item := range items {
		if item.Ticket != r.Ref || item.Kind != WaitingQuestion {
			continue
		}
		first, _, _ := strings.Cut(strings.TrimSpace(item.Text), "\n")
		if strings.TrimSpace(first) == question {
			return ""
		}
	}
	return "? " + question
}
