package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type answerEditor struct {
	cursor, source, anchor, scroll int
	selecting, preview             bool
}

func (m Model) answerOpen(p *prompt) bool {
	for _, it := range m.waiting() {
		if it.Kind == WaitingQuestion && !it.Spec && it.Ticket == p.d.Item.Ticket && it.Question == p.d.Item.Question && it.Text == p.d.Item.Text {
			return true
		}
	}
	return false
}

func moveCursor(text []rune, pos int, key string) int {
	start := pos
	for start > 0 && text[start-1] != '\n' {
		start--
	}
	end := pos
	for end < len(text) && text[end] != '\n' {
		end++
	}
	switch key {
	case "left":
		return max(0, pos-1)
	case "right":
		return min(len(text), pos+1)
	case "home":
		return start
	case "end":
		return end
	case "up":
		if start == 0 {
			return 0
		}
		prev := start - 1
		for prev > 0 && text[prev-1] != '\n' {
			prev--
		}
		return min(start-1, prev+pos-start)
	case "down":
		if end == len(text) {
			return end
		}
		next := end + 1
		for next < len(text) && text[next] != '\n' {
			next++
		}
		return min(next, end+1+pos-start)
	}
	return pos
}

func (m Model) editAnswer(msg tea.KeyMsg) Model {
	p := *m.prompt
	m.prompt = &p
	e := &p.editor
	key := msg.String()
	if e.preview {
		switch key {
		case "esc":
			e.preview = false
			p.typing = true
		case "up", "pgup":
			e.scroll = max(0, e.scroll-1)
		case "down", "pgdown":
			e.scroll++
		}
		return m
	}
	if key == "esc" {
		m.prompt = nil
		return m
	}
	if key == "tab" {
		e.selecting = !e.selecting
		return m
	}
	text := []rune(p.d.Text)
	insert := func(s string) {
		p.d.Text = string(text[:e.cursor]) + s + string(text[e.cursor:])
		e.cursor += len([]rune(s))
	}
	if e.selecting {
		source := []rune(p.d.Item.Text)
		switch key {
		case " ", "v":
			e.anchor = e.source
		case "q", "c":
			a, b := min(e.anchor, e.source), max(e.anchor, e.source)
			if a == b {
				return m
			}
			quote := "> " + strings.ReplaceAll(string(source[a:b]), "\n", "\n> ") + "\n\n"
			if e.cursor > 0 && text[e.cursor-1] != '\n' {
				quote = "\n" + quote
			}
			if key == "c" {
				quote += "**Comment** "
			}
			insert(quote)
			e.selecting = false
			e.anchor = e.source
		default:
			e.source = moveCursor(source, e.source, key)
		}
		return m
	}
	switch msg.Type {
	case tea.KeyCtrlS:
		if strings.TrimSpace(p.d.Text) != "" {
			e.preview = true
			e.scroll = 0
			p.typing = false
		}
	case tea.KeyEnter:
		insert("\n")
	case tea.KeyBackspace:
		if e.cursor > 0 {
			p.d.Text = string(text[:e.cursor-1]) + string(text[e.cursor:])
			e.cursor--
		}
	case tea.KeyDelete:
		if e.cursor < len(text) {
			p.d.Text = string(text[:e.cursor]) + string(text[e.cursor+1:])
		}
	case tea.KeyRunes, tea.KeySpace:
		insert(strings.ReplaceAll(string(msg.Runes), "\r\n", "\n"))
	default:
		e.cursor = moveCursor(text, e.cursor, key)
	}
	return m
}

// Wrap the original runes only for display. Selection offsets never refer to screen cells.
func editorWindow(text string, width, height, at, anchor, scroll int) []string {
	var rows []string
	var row strings.Builder
	cells, focus := 0, 0
	put := func(ch string) {
		n := lipgloss.Width(ch)
		if ch == "\n" || cells+n > width {
			rows = append(rows, row.String())
			row.Reset()
			cells = 0
		}
		if ch != "\n" {
			row.WriteString(ch)
			cells += n
		}
	}
	runes := []rune(text)
	for i := 0; i <= len(runes); i++ {
		if i == at {
			put("▏")
			focus = len(rows)
		}
		if i == anchor && anchor != at {
			put("┃")
		}
		if i < len(runes) {
			if runes[i] == '\t' {
				put("    ")
			} else {
				put(string(runes[i]))
			}
		}
	}
	rows = append(rows, row.String())
	if at >= 0 {
		scroll = max(0, focus-height/2)
	}
	start := min(scroll, max(0, len(rows)-height))
	return rows[start:min(len(rows), start+height)]
}

func (m Model) answerView() string {
	p := m.prompt
	e := p.editor
	w, h := max(1, m.opts.Width), max(6, m.opts.Height)
	status := ticketRef(p.d.Item.Ticket) + " · " + p.d.Item.Question
	switch {
	case m.pending:
		status = "Sending…"
	case !m.answerOpen(p):
		status = "Question closed or changed. Copy your draft."
	case m.refusal != "":
		status = m.refusal
	}
	rows := []string{shorten(status, w)}
	if e.preview {
		rows = append(rows, "PREVIEW")
		rows = append(rows, editorWindow(p.d.Text, w, h-3, -1, -1, e.scroll)...)
		rows = append(rows, shorten("y send · Esc edit · ↑↓ scroll", w))
	} else {
		hint := "Tab select · Ctrl+S preview · Esc cancel"
		if e.selecting {
			hint = "v mark · arrows · q quote · c comment · Tab edit"
		}
		rows = append(rows, shorten("QUESTION · "+hint, w))
		rows = append(rows, editorWindow(p.d.Item.Text, w, (h-4)/2, e.source, e.anchor, 0)...)
		rows = append(rows, "ANSWER")
		rows = append(rows, editorWindow(p.d.Text, w, h-len(rows)-1, e.cursor, -1, 0)...)
		rows = append(rows, shorten(hint, w))
	}
	return strings.Join(rows, "\n")
}
