package tui

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// Journal indexes stay stable when a poll appends entries.
type eventFocus struct {
	selected  int
	overrides map[int]bool
}

type eventPosition struct {
	index, start, end int
}

var historyMarkup = regexp.MustCompile("(`[^`]+`|\\*\\*[^*]+\\*\\*|\\[[^]]+\\]\\([^)]+\\))")

func (s styles) eventBody(text string, width int) []string {
	var lines []string
	fence := ""
	text = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, ansi.Strip(text))
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		trim := strings.TrimSpace(line)
		if fence != "" {
			if trim == fence {
				fence = ""
				continue
			}
			code := ansi.Hardwrap(strings.ReplaceAll(line, "\t", "    "), max(1, width-2), true)
			for _, part := range strings.Split(code, "\n") {
				lines = append(lines, s.fg(RoleAccent).Render("│ "+part))
			}
			continue
		}
		if strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			fence = trim[:3]
			continue
		}
		if trim == "" {
			if len(lines) > 0 && lines[len(lines)-1] != "" {
				lines = append(lines, "")
			}
			continue
		}
		style := s.fg(RoleText)
		if heading, body, ok := strings.Cut(trim, " "); ok && strings.Trim(heading, "#") == "" {
			trim = body
			style = style.Bold(true)
		}
		if strings.HasPrefix(trim, "- ") || strings.HasPrefix(trim, "* ") {
			trim = "• " + trim[2:]
		}
		var b strings.Builder
		last := 0
		for _, span := range historyMarkup.FindAllStringIndex(trim, -1) {
			b.WriteString(style.Render(trim[last:span[0]]))
			token := trim[span[0]:span[1]]
			switch token[0] {
			case '`':
				b.WriteString(s.fg(RoleAccent).Render(token[1 : len(token)-1]))
			case '*':
				b.WriteString(style.Bold(true).Render(token[2 : len(token)-2]))
			case '[':
				label, url, _ := strings.Cut(token[1:len(token)-1], "](")
				b.WriteString(style.Render(label+" ") + s.fg(RoleAccent).Render(url))
			}
			last = span[1]
		}
		b.WriteString(style.Render(trim[last:]))
		lines = append(lines, strings.Split(ansi.Wrap(b.String(), width, ""), "\n")...)
	}
	return lines
}

func eventOrder(entries []journal.Entry) []int {
	questions := map[string]int{}
	answers := map[string][]int{}
	for i, e := range entries {
		if e.ID == "" {
			continue
		}
		switch e.Kind {
		case journal.Question:
			questions[e.ID] = i
		case journal.Answer:
			answers[e.ID] = append(answers[e.ID], i)
		}
	}
	var order []int
	for i, e := range slices.Backward(entries) {
		q, paired := questions[e.ID]
		if paired && e.Kind == journal.Answer {
			continue
		}
		order = append(order, i)
		if paired && i == q {
			order = append(order, answers[e.ID]...)
		}
	}
	return order
}

func (m Model) eventLines(entries []journal.Entry, w int, lines []string, positions *[]eventPosition) []string {
	s := m.st
	dim := s.fg(RoleTextDim)
	w = min(w, 92)
	day := ""
	order := eventOrder(entries)
	selected := m.inbox.events.selected
	if selected == 0 && len(order) > 0 {
		selected = order[0] + 1
	}
	for n, i := range order {
		e := entries[i]
		reply := e.Kind == journal.Answer && n > 0 && e.ID != "" && entries[order[n-1]].ID == e.ID
		label, text, role := entryText(e)
		if e.Kind == journal.Answer {
			role = RoleOK
		}
		if e.Kind == journal.Checkpoint && e.Checkpoint != nil && e.Checkpoint.Red {
			label += " · Failed"
		}
		if e.Kind == journal.Decision && e.Decision != nil {
			text += "\n" + choice(*e.Decision)
		}
		if label == "ci" {
			label = "CI"
		} else if label != "" {
			label = strings.ToUpper(label[:1]) + strings.ReplaceAll(label[1:], "_", " ")
		}
		if date := e.At.UTC().Format("02 Jan 2006"); !e.At.IsZero() && date != day {
			day = date
			lines = append(lines, dim.Render(day+" · UTC"))
		} else if n > 0 && !reply {
			lines = append(lines, s.fg(RoleBorder).Render(strings.Repeat("─", w)))
		}
		start := len(lines)
		marker := "  "
		if selected == i+1 {
			marker = "› "
		}
		stamp := e.At.UTC().Format("15:04")
		if e.At.IsZero() {
			stamp = "     "
		}
		head := dim.Render(stamp+" ") + s.fg(role).Bold(true).Render(marker+label)
		indent := s.space(8)
		if reply {
			indent += s.fg(RoleBorder).Render("│ ")
		}
		width := max(1, w-lipgloss.Width(indent))
		actor := cleanInbox(actorName(e.Actor))
		lines = append(lines, s.spread(head, dim.Render(ansi.Truncate(actor, max(0, w-lipgloss.Width(head)-1), "…")), w))
		body := s.eventBody(text, width)
		expanded, ok := m.inbox.events.overrides[i]
		if !ok {
			expanded = m.inbox.history
		}
		fold := len(body) > 3
		if fold && !expanded {
			body = body[:2]
			if body[1] == "" {
				body = body[:1]
			}
		}
		for _, line := range body {
			lines = append(lines, indent+line)
		}
		if fold {
			action := "+ Show more"
			if expanded {
				action = "− Show less"
			}
			lines = append(lines, indent+s.fg(RoleAccent).Render(action))
		}
		if positions != nil {
			*positions = append(*positions, eventPosition{i, start, len(lines)})
		}
		lines = append(lines, "")
	}
	return lines
}

func (m Model) focusEvent(rows []inboxRow, step int, toggle bool) Model {
	if len(rows) == 0 {
		return m
	}
	b := &m.inbox
	w, room := m.opts.Width, m.opts.Height-4-len(m.failureLines())
	if m.feedback != "" {
		room--
	}
	if !b.full && w >= 68 {
		w -= w * 42 / 100
	} else if !b.full && room >= 14 {
		room -= min(3, len(rows)) + 1
	}
	var positions []eventPosition
	m.inboxDetail(rows[m.inboxIndex(rows)], max(1, w-3), &positions)
	if len(positions) == 0 {
		return m
	}
	i := max(0, slices.IndexFunc(positions, func(pos eventPosition) bool { return pos.index+1 == b.events.selected }))
	pos := positions[max(0, min(i+step, len(positions)-1))]
	b.events.selected = pos.index + 1
	if toggle {
		state, ok := b.events.overrides[pos.index]
		if !ok {
			state = b.history
		}
		next := map[int]bool{}
		maps.Copy(next, b.events.overrides)
		next[pos.index] = !state
		b.events.overrides = next
	}
	if pos.start < b.scroll || pos.end > b.scroll+room || toggle && pos.start > b.scroll+room/2 {
		b.scroll = max(0, pos.start-1)
	}
	return m
}

func eventHit(i int) string { return fmt.Sprintf("event:%d", i) }
