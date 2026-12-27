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
	columns := m.boardGroups()
	cardWidth := max(m.opts.Width, 1)
	panelWidth := m.boardPanelWidth()
	if m.wideBoard() {
		cardWidth = panelWidth - 4
	}
	framed := cardWidth >= 8
	if framed {
		cardWidth -= 2
	}
	cardLine := func(text string) string {
		return pad(cardSummary(text, cardWidth), cardWidth)
	}
	var out []string
	var starts []int
	selectedRef := ""
	if rows := m.boardRows(); len(rows) > 0 {
		selectedRef = rows[min(m.row, len(rows)-1)].Ref
	}
	for _, column := range columns {
		starts = append(starts, len(out))
		rows, collapsed := column.rows, column.collapsed
		mark := "− "
		if collapsed {
			mark = "+ "
		}
		role := RoleOK
		for _, state := range stateRoles {
			if state.state == column.state {
				role = state.role
			}
		}
		out = append(out, m.st.fg(role).Bold(true).Render(fmt.Sprintf("%s%s (%d)", mark, column.name, len(rows))))
		if collapsed {
			continue
		}
		for _, row := range rows {
			start := len(out)
			mark := "  "
			bg := RoleBg
			if selectedRef == row.Ref {
				mark = "> "
				bg = RoleSurface
			}
			line := fmt.Sprintf("%s%s %s %s · %s", mark, ticketRef(row.Ref), row.priority(), row.Title, age(row.Age))
			out = append(out, m.st.on(RoleText, bg).Render(cardLine(line)))
			for _, slot := range m.opts.Agents.Slots {
				if slot.Run != nil && slot.Run.Ref == row.Ref {
					out = append(out, m.st.on(RoleText, bg).Render(cardLine("  "+slot.Profile+" · "+slot.Run.Stage+" · "+slot.Run.Detail)))
				}
			}
			if len(row.Children) > 0 {
				out = append(out, m.st.on(RoleText, bg).Render(pad(fmt.Sprintf("  %d/%d children done", row.CompletedChildren, len(row.Children)), cardWidth)))
			}
			waiting := row.waitingSummary(m.status().Waiting)
			if row.Hold != "" {
				hold := row.Hold
				prefix := "hold: " + hold
				if waiting == prefix {
					waiting = ""
				} else if hold == "waiting_dependency" && strings.HasPrefix(waiting, prefix+" (") && strings.HasSuffix(waiting, ")") {
					hold = "Needs " + strings.TrimSuffix(strings.TrimPrefix(waiting, prefix+" ("), ")")
					waiting = ""
				}
				role := RoleWarn
				if row.Hold == "budget_exceeded" || row.Hold == "attempts_exhausted" {
					role = RoleErr
				}
				out = append(out, m.st.on(role, bg).Render(cardLine("  ◐ "+hold)))
			}
			if waiting != "" && waiting != "-" {
				out = append(out, m.st.on(RoleText, bg).Render(cardLine("  "+waiting)))
			}
			for _, item := range m.status().Waiting {
				if item.Ticket == row.Ref && actionable(item) {
					label := item.Text
					if item.Kind == WaitingPullRequest {
						label = "Approval"
					}
					suffix := " · " + age(item.Age)
					summary := cardSummary(strings.TrimSpace(label), cardWidth-4-lipgloss.Width(suffix))
					out = append(out, m.st.on(RoleWarn, bg).Render(pad("  ? "+summary+suffix, cardWidth)))
				}
			}
			if framed {
				border := m.st.fg(role)
				if selectedRef == row.Ref {
					border = m.st.fg(RoleAccent)
				}
				for i := start; i < len(out); i++ {
					left, right := "│", "│"
					if i == start && len(out) > start+1 {
						left, right = "╭", "╮"
					} else if i > start && i == len(out)-1 {
						left, right = "╰", "╯"
					}
					out[i] = border.Render(left) + out[i] + border.Render(right)
				}
			}
		}
	}
	if m.wideBoard() {
		starts = append(starts, len(out))
		width := panelWidth
		panelHeight := height - (len(columns) - stageCount)
		panels := make([][]string, stageCount)
		for i := range panels {
			section := out[starts[i]:starts[i+1]]
			body := section[1:]
			selected := -1
			for j, line := range body {
				if strings.Contains(line, "> ") {
					selected = j
					break
				}
			}
			from := max(selected-(panelHeight-2)+1, 0)
			panels[i] = m.panel(section[0], "", body[from:], width, panelHeight, selected >= 0, fillRange{})
		}
		var wide []string
		for y := range panelHeight {
			var parts []string
			for _, panel := range panels {
				parts = append(parts, panel[y])
			}
			wide = append(wide, strings.Join(parts, m.st.space(1)))
		}
		for i := stageCount; i < len(columns); i++ {
			wide = append(wide, out[starts[i]:starts[i+1]]...)
		}
		return wide[:min(len(wide), height)]
	}
	from := 0
	for i, line := range out {
		if strings.Contains(line, "> ") {
			from = max(i-height+1, 0)
			break
		}
	}
	return out[from:min(len(out), from+max(height, 0))]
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
	return m.opts.Width >= 240 && m.bodyHeight()-len(m.failureLines()) >= 6 && !m.doneOpen && !m.history && !m.needsOnly && m.filter == ""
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
		slices.SortFunc(g.rows, m.compare)
	}
	return groups
}

func (m Model) boardKey(msg tea.KeyMsg) (Model, bool) {
	if m.log != nil {
		return m.logKey(msg)
	}
	rows := m.boardRows()
	if m.fullPreview {
		_, height := m.detailSize(m.bodyHeight() - len(m.failureLines()))
		page := max(height-2, 1)
		switch msg.String() {
		case "R":
			m.runsOpen = !m.runsOpen
			return m, true
		case "[", "]":
			if len(rows) > 0 {
				step := 1
				if msg.String() == "[" {
					step = -1
				}
				m.runSelection = max(0, min(m.runSelection+step, len(rows[min(m.row, len(rows)-1)].Runs)-1))
			}
			return m, true
		case "J":
			m.journalClosed = !m.journalClosed
			return m, true
		case "A":
			m.answersOpen = !m.answersOpen
			return m, true
		case "ctrl+d":
			m.previewTop += max(page/2, 1)
			return m, true
		case "ctrl+u":
			m.previewTop = max(m.previewTop-max(page/2, 1), 0)
			return m, true
		case "pgdown":
			m.previewTop += page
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
		runs := rows[min(m.row, len(rows)-1)].Runs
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
			m.previewTop++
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
	m.contentRef, m.content, m.contentOK = ref, "", false
	if m.opts.TicketContent != nil {
		body, err := m.opts.TicketContent(ref)
		if err != nil {
			m.refusal = err.Error()
		} else {
			m.content, m.contentOK = body, true
		}
	}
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

func (m Model) boardMatches(row TicketRow) bool {
	if !m.matches(row) {
		return false
	}
	switch m.boardFilter {
	case 1:
		for _, slot := range m.opts.Agents.Slots {
			if slot.Run != nil && slot.Run.Ref == row.Ref {
				return true
			}
		}
		return false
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
