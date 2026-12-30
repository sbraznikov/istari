package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type inboxState struct {
	events                               eventFocus
	active, full, history, palette, help bool
	project, ref, query                  string
	cursor, scroll                       int
}

type inboxRow struct {
	ticket         *TicketRow
	project, group int
	item           *WaitingItem
}

// Inbox opens the cross-project inbox without changing any ticket.
func (m Model) Inbox() Model {
	m.filtering = false
	m.inbox = inboxState{active: true}
	m.help, m.fullPreview, m.log = false, false, nil
	return m.pickInbox(m.inboxRows(false), 0)
}

func (m Model) inboxRows(all bool) []inboxRow {
	var rows []inboxRow
	today := m.now().UTC().Format(time.DateOnly)
	for i, p := range m.opts.Projects {
		if !all && m.inbox.project != "" && p.Project != m.inbox.project {
			continue
		}
		waiting := map[string]*WaitingItem{}
		for j := range p.Waiting {
			it := &p.Waiting[j]
			if !actionable(*it) {
				continue
			}
			if prev := waiting[it.Ticket]; prev == nil || it.Kind < prev.Kind {
				waiting[it.Ticket] = it
			}
		}
		for j := range p.Tickets {
			t := &p.Tickets[j]
			r := inboxRow{ticket: t, project: i, item: waiting[t.Ref]}
			switch {
			case t.State == "canceled" || t.State == "done" && t.Completed.UTC().Format(time.DateOnly) != today:
				if !all && t.Ref != m.inbox.ref {
					continue
				}
				r.group = 4
			case t.State == "done":
				r.group = 2
			case r.item != nil:
				r.group = 0
			case t.Hold != "" || t.State == "new" && !t.Refining || t.State == "ready":
				r.group = 3
			default:
				r.group = 1
			}
			rows = append(rows, r)
		}
	}
	slices.SortFunc(rows, func(a, b inboxRow) int {
		if a.group != b.group {
			return a.group - b.group
		}
		if a.group == 0 && a.item.Kind != b.item.Kind {
			return int(a.item.Kind) - int(b.item.Kind)
		}
		if a.group == 2 {
			return cmp.Or(b.ticket.Completed.Compare(a.ticket.Completed), strings.Compare(a.ticket.Ref, b.ticket.Ref))
		}
		return cmp.Or(b.ticket.Updated.Compare(a.ticket.Updated), strings.Compare(a.ticket.Ref, b.ticket.Ref))
	})
	return rows
}

func (m Model) inboxIndex(rows []inboxRow) int {
	return max(0, slices.IndexFunc(rows, func(r inboxRow) bool { return r.ticket.Ref == m.inbox.ref }))
}

func (m Model) pickInbox(rows []inboxRow, i int) Model {
	m.feedback = ""
	m.inbox.events = eventFocus{}
	m.inbox.ref = ""
	m.inbox.scroll = 0
	if len(rows) > 0 {
		r := rows[max(0, min(i, len(rows)-1))]
		m.project = r.project
		m.inbox.ref = r.ticket.Ref
	}
	return m
}

type inboxChoice struct{ label, ref string }

func (m Model) choices() []inboxChoice {
	var choices []inboxChoice
	add := func(label, ref string) {
		if strings.Contains(strings.ToLower(label), strings.ToLower(m.inbox.query)) {
			choices = append(choices, inboxChoice{label, ref})
		}
	}
	add("Toggle history", "")
	add("All projects", "")
	add("Ticket board", "")
	add("Needs you", "")
	for _, r := range m.inboxRows(true) {
		add(m.opts.Projects[r.project].Project+" "+ticketRef(r.ticket.Ref)+"  "+r.ticket.Title, r.ticket.Ref)
	}
	return choices
}

func (m Model) paletteKey(msg tea.KeyMsg) Model {
	b := &m.inbox
	switch msg.String() {
	case "esc", "ctrl+k":
		b.palette = false
	case "up", "ctrl+p":
		b.cursor = max(0, b.cursor-1)
	case "down", "ctrl+n":
		b.cursor = min(b.cursor+1, max(0, len(m.choices())-1))
	case "backspace", "ctrl+h":
		r := []rune(b.query)
		b.query = string(r[:max(0, len(r)-1)])
		b.cursor = 0
	case "enter":
		list := m.choices()
		if len(list) == 0 {
			return m
		}
		choice := list[min(b.cursor, len(list)-1)]
		b.palette = false
		if choice.ref != "" {
			b.project = ""
			b.ref = choice.ref
			b.full = false
			rows := m.inboxRows(false)
			return m.pickInbox(rows, m.inboxIndex(rows))
		}
		switch choice.label {
		case "Toggle history":
			b.events = eventFocus{}
			b.history = !b.history
			b.scroll = 0
		case "All projects":
			return m.Inbox()
		case "Ticket board":
			return m.legacy(0)
		case "Needs you":
			return m.legacy(2)
		}
	default:
		if msg.Type == tea.KeyRunes || msg.Type == tea.KeySpace {
			b.query += strings.Join(strings.FieldsFunc(string(msg.Runes), func(r rune) bool { return r < 32 }), " ")
			b.cursor = 0
		}
	}
	return m
}

func (m Model) legacy(tab int) Model {
	m.inbox.active = false
	m.tab = tab
	m.row, m.item, m.previewTop = 0, 0, 0
	for i, it := range m.waiting() {
		if it.Ticket == m.inbox.ref {
			m.item = i
			break
		}
	}
	for i, t := range m.boardRows() {
		if t.Ref == m.inbox.ref {
			m.row = i
			break
		}
	}
	return m
}

func (m Model) switchInbox(name string) Model {
	m.inbox = inboxState{active: true, project: name}
	return m.pickInbox(m.inboxRows(false), 0)
}

func (m Model) inboxKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "ctrl+c" || (!m.inbox.palette && msg.String() == "q") {
		return m, tea.Quit
	}
	if m.inbox.palette {
		return m.paletteKey(msg), nil
	}
	return m.inboxAction(msg.String()), nil
}

func (m Model) inboxAction(key string) Model {
	if m.inbox.help {
		m.inbox.help = false
		return m
	}
	rows := m.inboxRows(false)
	i := m.inboxIndex(rows)
	b := &m.inbox
	switch key {

	case "1", "2", "3":
		return m.legacy(int(key[0] - '1'))
	case "0":
		return m.Inbox()
	case "ctrl+k", "/":
		b.palette = true
		b.query = ""
		b.cursor = 0
	case "tab", "P", "right", "shift+tab", "left":
		names := []string{""}
		for _, p := range m.opts.Projects {
			names = append(names, p.Project)
		}
		step := 1
		if key == "left" || key == "shift+tab" {
			step = -1
		}
		return m.switchInbox(names[(slices.Index(names, b.project)+step+len(names))%len(names)])
	case "esc":
		if !b.full && (b.events.selected != 0 || b.history) {
			b.events = eventFocus{}
			b.history = false
			b.scroll = 0
			return m
		}
		if b.full {
			b.full = false
			b.events = eventFocus{}
			b.history = false
			b.scroll = 0
		} else {
			return m.Inbox()
		}
	case "enter":
		b.full = !b.full
		b.events = eventFocus{}
		b.history = b.full
		b.scroll = 0
	case "h", "H":
		b.events = eventFocus{}
		b.history = !b.history
		b.scroll = 0
	case "pgdown", "ctrl+d":
		if len(rows) > 0 {
			w := m.opts.Width
			if !b.full && w >= 68 {
				w -= w * 42 / 100
			}
			room := m.opts.Height - 4 - len(m.failureLines())
			if m.opts.Width < 68 && !b.full && room >= 14 {
				room -= min(3, len(rows)) + 1
			}
			limit := max(0, len(m.inboxDetail(rows[i], max(1, w-3), nil))-max(1, room))
			b.scroll = min(limit, b.scroll+max(1, (m.opts.Height-7)/2))
		}
	case "pgup", "ctrl+u":
		b.scroll = max(0, b.scroll-max(1, (m.opts.Height-7)/2))
	case " ":
		return m.focusEvent(rows, 0, true)
	case "down", "j", "up", "k":
		if (b.full || b.history || b.events.selected != 0) && (key == "up" || key == "down") {
			step := 1
			if key == "up" {
				step = -1
			}
			return m.focusEvent(rows, step, false)
		}
		if len(rows) > 0 {
			step := 1
			if key == "up" || key == "k" {
				step = -1
			}
			return m.pickInbox(rows, (i+step+len(rows))%len(rows))
		}
	case "a", "A":
		if len(rows) > 0 && rows[i].ticket.Ref == b.ref && rows[i].item != nil {
			it := *rows[i].item
			if it.Kind == WaitingQuestion && !it.Spec {
				m.project = rows[i].project
				m.prompt = actionPrompt(it, "e")
			} else {
				return m.legacy(tabDecisions)
			}
		}
	case "?":
		b.help = true
	case "T":
		m = m.nextTheme()
	}
	return m
}

func cleanInbox(s string) string { return strings.Join(strings.Fields(ansi.Strip(s)), " ") }

func (r inboxRow) status() string {
	if r.group == 0 && r.item.Kind == WaitingQuestion {
		return "Needs answer"
	}
	return strings.ReplaceAll(cmp.Or(r.ticket.Hold, r.ticket.State), "_", " ")
}

func (m Model) inboxDetail(r inboxRow, w int, positions *[]eventPosition) []string {
	s := m.st
	dim, accent := s.fg(RoleTextDim), s.fg(RoleAccent)
	t := r.ticket
	status := s.fg(RoleText)
	if r.group == 0 {
		status = s.fg(RoleWarn)
	}
	if r.group == 2 {
		status = s.fg(RoleOK)
	}
	lines := []string{s.spread(accent.Render(ticketRef(t.Ref)), status.Render(r.status()), w), ""}
	for _, line := range wrap(cleanInbox(t.Title), w) {
		lines = append(lines, s.fg(RoleText).Bold(true).Render(ansi.Truncate(line, w, "…")))
	}
	if t.DeliveryMode != "" {
		label := "Pull request"
		if t.DeliveryMode == "direct" {
			label = "Direct"
		}
		if t.TargetBranch != "" {
			label += " → " + t.TargetBranch
		}
		lines = append(lines, dim.Render(label))
	}
	stage := map[string]int{"new": 0, "ready": 0, "planning": 1, "in_progress": 2, "in_review": 4, "awaiting_approval": 5, "done": 6}
	pos, known := stage[t.State]
	if t.WorkState.Stage == "verify" && t.State != "done" {
		pos = 3
	}
	if known {
		var parts []string
		names := []string{"Ticket", "Plan", "Code", "Tests", "Review", "Deliver"}
		if w < 44 {
			names = []string{"Task", "Plan", "Code", "Test", "Rev", "Ship"}
		}
		for i, name := range names {
			role := RoleTextDim
			if i == pos {
				role = RoleAccent
				if r.group == 0 {
					role = RoleWarn
				}
			} else if i < pos {
				role = RoleOK
			}
			parts = append(parts, s.fg(role).Render(name))
		}
		gap := max(1, (w-lipgloss.Width(strings.Join(parts, "")))/5)
		lines = append(lines, "", strings.Join(parts, s.fg(RoleBorder).Render(strings.Repeat("─", gap))))
	}
	if r.group == 0 {
		it := r.item
		heading, action := "Decision", "[A] Open decision"
		if it.Kind == WaitingQuestion && !it.Spec {
			heading, action = "Question", "[A] Answer"
		}
		lines = append(lines, "", s.fg(RoleWarn).Render("│ "+heading))
		for _, line := range wrap(cleanInbox(cmp.Or(it.Text, it.Refusal, it.Hold, it.Evidence, r.status())), max(1, w-2)) {
			lines = append(lines, s.fg(RoleWarn).Render("│ ")+s.fg(RoleText).Render(ansi.Truncate(line, w-2, "…")))
		}
		lines = append(lines, accent.Render("  "+action+" →"))
	} else if t.Waiting != "" || t.Hold != "" {
		for _, l := range wrap(cleanInbox(cmp.Or(t.Waiting, t.Hold)), w) {
			lines = append(lines, s.fg(RoleWarn).Render(l))
		}
	}
	lines = append(lines, "", s.fg(RoleBorder).Render(strings.Repeat("─", w)), s.spread(s.fg(RoleText).Bold(true).Render("History"), dim.Render("[H] "+map[bool]string{true: "collapse", false: "show all"}[m.inbox.history]), w))
	if len(t.Journal) == 0 {
		lines = append(lines, dim.Render("No journal entries"))
	}
	lines = m.eventLines(t.Journal, w, lines, positions)
	if m.inbox.full {
		lines = append(lines, "", accent.Render("Runs"))
		if len(t.Runs) == 0 {
			lines = append(lines, dim.Render("No runs"))
		}
		for _, run := range slices.Backward(t.Runs) {
			lines = append(lines, s.fg(RoleText).Render(fmt.Sprintf("%s  %s  %s  $%.2f", run.Started.UTC().Format("15:04"), run.Profile, run.State, run.Cost)))
		}
	}
	return lines
}

type inboxHit struct {
	x, y, end int
	key       string
}

func (m Model) inboxView(hits *[]inboxHit) string {
	w, h := max(1, m.opts.Width), max(1, m.opts.Height)
	m.st = newStyles(inboxTheme(m.opts.Theme), m.opts.Profile)
	s := m.st
	dim, accent := s.fg(RoleTextDim), s.fg(RoleAccent)
	hit := func(x, y, end int, key string) {
		if hits != nil {
			*hits = append(*hits, inboxHit{x, y, end, key})
		}
	}
	right := dim.Render("Search & commands [Ctrl+K]")
	if w < 56 {
		right = dim.Render("[Ctrl+K]")
	}
	head := accent.Bold(true).Render("◆ ") + s.fg(RoleText).Bold(true).Render("ISTARI")
	if m.pollFailure != "" {
		head += s.fg(RoleErr).Render("  Offline · " + m.lastData.UTC().Format("15:04 UTC"))
	} else if w >= 46 {
		head += s.fg(RoleOK).Render("  ● ") + dim.Render("Daemon online")
	}
	lines := []string{s.spread(head, right, w)}
	hit(w-lipgloss.Width(right), 0, w, "ctrl+k")
	rows := m.inboxRows(false)
	total := 0
	counts := map[string]int{}
	for _, p := range m.opts.Projects {
		for _, t := range p.Tickets {
			if t.State != "done" && t.State != "canceled" || t.State == "done" && t.Completed.UTC().Format(time.DateOnly) == m.now().UTC().Format(time.DateOnly) {
				counts[p.Project]++
				total++
			}
		}
	}
	tabs := ""
	tab := func(name, label string, n int) {
		st := dim
		if m.inbox.project == name {
			st = accent.Underline(true)
		}
		x := lipgloss.Width(tabs)
		tabs += st.Render(fmt.Sprintf("%s %d", label, n)) + s.space(3)
		hit(x, 1, lipgloss.Width(tabs), "project:"+name)
	}
	tab("", "All", total)
	if w < 68 && m.inbox.project != "" {
		tab(m.inbox.project, m.inbox.project, counts[m.inbox.project])
	}
	for _, p := range m.opts.Projects {
		if w < 68 && p.Project == m.inbox.project {
			continue
		}
		tab(p.Project, p.Project, counts[p.Project])
	}
	lines = append(lines, s.spread(tabs, dim.Render(m.now().UTC().Format("15:04 UTC")), w), s.fg(RoleBorder).Render(strings.Repeat("─", w)))
	lines = append(lines, m.failureLines()...)
	if m.feedback != "" {
		lines = append(lines, accent.Render(m.feedback))
	}
	room := max(0, h-len(lines)-1)
	footer := "↑↓ Select   Enter Open   H History   Space Toggle   Tab Project   Esc Back   1 Board   ? Help   Q Quit"
	if m.inbox.full || m.inbox.history || m.inbox.events.selected != 0 {
		footer = "↑↓ Event   Space Toggle   H Toggle all   PgUp/PgDn Scroll   j/k Ticket   Esc Back"
	}
	if m.inbox.help {
		footer = "Esc Back"
		for _, hint := range []string{"Inbox", "↑↓ / j k   Select a ticket", "Tab / Shift+Tab   Switch project", "Ctrl+K   Search tickets and commands", "Enter   Toggle full detail", "A   Answer or open a decision", "H   Expand or collapse all events", "Space   Toggle one event", "↑↓   Select an event in expanded history", "PgUp / PgDn   Scroll detail", "1   Board    2   Tickets    3   Decisions", "0   Return to inbox", "T   Theme    Q   Quit"} {
			lines = append(lines, s.fg(RoleText).Render(hint))
		}
	} else if m.inbox.palette {
		footer = "↑↓ Select   Enter Run   Esc Cancel"
		lines = append(lines, accent.Render("› "+m.inbox.query+"▏"))
		list := m.choices()
		sel := min(m.inbox.cursor, len(list)-1)
		if len(list) == 0 {
			lines = append(lines, dim.Render("No matches"))
		}
		for i := max(0, sel-room+2); i < len(list) && len(lines) < h-1; i++ {
			st := s.fg(RoleText)
			mark := "  "
			if i == sel {
				st = s.filled().fg(RoleAccent)
				mark = "› "
			}
			hit(0, len(lines), w, fmt.Sprintf("choice:%d", i))
			lines = append(lines, st.Width(w).Render(ansi.Truncate(mark+cleanInbox(list[i].label), w, "…")))
		}
	} else if len(rows) == 0 {
		lines = append(lines, dim.Render("No tickets · Ctrl+K to search history"))
	} else {
		sel := m.inboxIndex(rows)
		left := w * 42 / 100
		if w < 68 || m.inbox.full {
			left = 0
		}
		if left == 0 && !m.inbox.full && room >= 14 {
			start := max(0, min(sel-1, len(rows)-3))
			for i := start; i < min(start+3, len(rows)); i++ {
				r := rows[i]
				style := dim
				mark := "  "
				if i == sel {
					style = s.filled().fg(RoleAccent)
					mark = "▌ "
				}
				hit(0, len(lines), w, "row:"+r.ticket.Ref)
				lines = append(lines, style.Width(w).Render(ansi.Truncate(mark+ticketRef(r.ticket.Ref)+" "+cleanInbox(r.ticket.Title), w, "…")))
			}
			lines = append(lines, s.fg(RoleBorder).Render(strings.Repeat("─", w)))
			room = h - len(lines) - 1
		}
		dw := max(1, w-left-3)
		var positions []eventPosition
		detail := m.inboxDetail(rows[sel], dw, &positions)
		top := min(m.inbox.scroll, max(0, len(detail)-room))
		if hits != nil {
			for _, pos := range positions {
				for y := max(top, pos.start); y < min(top+room, pos.end); y++ {
					hit(left, len(lines)+y-top, w, eventHit(pos.index))
				}
			}
		}
		detail = detail[top:]
		var list []string
		if left > 0 {
			var sizes [5]int
			for _, r := range rows {
				sizes[r.group]++
			}
			start := max(0, sel-room/3)
			for start < sel && (sel-start+1)*3+rows[sel].group-rows[start].group > room {
				start++
			}
			for i := start; i < len(rows) && len(list) < room; i++ {
				r := rows[i]
				t := r.ticket
				if i == start || rows[i-1].group != r.group {
					title := [...]string{"NEEDS YOU", "IN PROGRESS", "DONE TODAY", "QUEUE & HOLDS", "ARCHIVE"}[r.group]
					st := dim
					if r.group == 0 {
						st = s.fg(RoleWarn)
					}
					list = append(list, st.Render(fmt.Sprintf("%s · %d", title, sizes[r.group])))
				}
				mark, role := "◐", RoleAccent
				switch r.group {
				case 0:
					mark, role = "?", RoleWarn
				case 2:
					mark, role = "✓", RoleOK
				case 3, 4:
					mark, role = "·", RoleTextDim
				}
				style := s
				prefix := " "
				color := RoleText
				if sel == i {
					style = s.filled()
					prefix = "▌"
					color = RoleAccent
				}
				title := style.fg(RoleAccent).Render(prefix) + style.fg(role).Render(mark+" ") + style.fg(color).Render(ansi.Truncate(cleanInbox(t.Title), left-4, "…"))
				meta := ticketRef(t.Ref) + " · " + r.status() + " · " + age(t.Age)
				info := style.fg(RoleTextDim).Render("   " + ansi.Truncate(meta, left-4, "…"))
				for _, line := range []string{title, info} {
					hit(0, len(lines)+len(list), left, "row:"+t.Ref)
					list = append(list, line+style.space(left-1-lipgloss.Width(line)))
				}
				list = append(list, "")
			}
		}
		for i := range room {
			line := ""
			if left > 0 {
				if i < len(list) {
					line = list[i]
				}
				line = s.fit(line, left) + s.fg(RoleBorder).Render("│")
			}
			line += s.space(2)
			if i < len(detail) {
				line += detail[i]
				plain := strings.TrimSpace(ansi.Strip(detail[i]))
				if strings.HasPrefix(plain, "[A]") {
					hit(left, len(lines), w, "a")
				}
				if strings.HasPrefix(plain, "History") && strings.Contains(plain, "[H]") {
					hit(left, len(lines), w, "h")
				}
			}
			lines = append(lines, line)
		}
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	lines = lines[:h]
	lines[h-1] = dim.Render(footer)
	for i, line := range lines {
		lines[i] = s.fit(ansi.Truncate(line, w, ""), w)
	}
	return strings.Join(lines, "\n")
}

func (m Model) inboxMouse(msg tea.MouseMsg) Model {
	if m.inbox.help {
		return m
	}
	if !m.inbox.palette {
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			return m.inboxAction("up")
		case tea.MouseButtonWheelDown:
			return m.inboxAction("down")
		}
	}
	if msg.Button != tea.MouseButtonLeft || msg.Action != tea.MouseActionRelease {
		return m
	}
	var hits []inboxHit
	m.inboxView(&hits)
	for _, hit := range hits {
		if hit.y != msg.Y || msg.X < hit.x || msg.X >= hit.end {
			continue
		}
		kind, value, _ := strings.Cut(hit.key, ":")
		if m.inbox.palette && kind != "choice" {
			continue
		}
		switch kind {
		case "project":
			return m.switchInbox(value)
		case "a", "h":
			return m.inboxAction(kind)
		case "event":
			var index int
			if _, err := fmt.Sscan(value, &index); err == nil {
				m.inbox.events.selected = index + 1
				return m.focusEvent(m.inboxRows(false), 0, true)
			}
		case "row":
			rows := m.inboxRows(false)
			for i, r := range rows {
				if r.ticket.Ref == value {
					return m.pickInbox(rows, i)
				}
			}
		case "ctrl+k":
			m.inbox.palette = true
			m.inbox.query = ""
			m.inbox.cursor = 0
		case "choice":
			if _, err := fmt.Sscan(value, &m.inbox.cursor); err == nil {
				return m.paletteKey(tea.KeyMsg{Type: tea.KeyEnter})
			}
		}
		break
	}
	return m
}
