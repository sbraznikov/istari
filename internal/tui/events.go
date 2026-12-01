package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sbraznikov/istari/internal/store"
)

// tabEvents is the index of the Events screen in tabNames.
const tabEvents = 2

// keptEvents is the number of newest events that the Events screen keeps.
const keptEvents = 1000

// eventLog is the state of the Events screen (spec section 10.3).
type eventLog struct {
	// events are the events read, in the order of the log.
	events []store.Event
	// after is the cursor of the last event read.
	after store.Cursor
}

// eventsMsg is the result of one read of the log.
type eventsMsg struct {
	events []store.Event
	err    error
}

// loadEvents reads the events after the last one read; nil without
// Options.Events.
func (m Model) loadEvents() tea.Cmd {
	read, after := m.opts.Events, m.log.after
	if read == nil {
		return nil
	}
	return func() tea.Msg {
		evs, err := read(after)
		return eventsMsg{events: evs, err: err}
	}
}

// eventsRead adds the events of a read to the log of the screen.
func (m Model) eventsRead(msg eventsMsg) (Model, tea.Cmd) {
	if len(msg.events) > 0 {
		all := append(m.log.events, msg.events...)
		m.log.events = all[max(len(all)-keptEvents, 0):]
		m.log.after = msg.events[len(msg.events)-1].Cursor
	}
	return m, nil
}

// column is a column of the event table: its title and width, from
// docs/tui/events.png. The last column takes the rest of the line.
type column struct {
	title string
	width int
}

var eventColumns = []column{{"TIME", 11}, {"EVENT", 25}, {"TICKET", 16}, {"ACTOR", 18}, {"DETAIL", 0}}

// eventsPanel is the Events panel of docs/tui/events.png in height lines:
// the border with the title, the filter line and the table, newest event
// on top.
func (m Model) eventsPanel(height int) []string {
	s := m.st
	inner := max(m.opts.Width-4, 0)
	var rows []string
	rows = append(rows, "", "")
	var head []string
	for _, c := range eventColumns {
		head = append(head, s.fg(RoleTextDim).Render(cell(c.title, c.width)))
	}
	rows = append(rows, strings.Join(head, ""))
	for i := len(m.log.events) - 1; i >= 0; i-- {
		rows = append(rows, m.eventRow(m.log.events[i]))
	}

	out := []string{m.border("╭", "╮", s.fg(RoleAccent).Bold(true).Render("Events"))}
	for i := range max(height-2, 0) {
		line := ""
		if i < len(rows) {
			line = rows[i]
		}
		line = truncate(line, inner)
		out = append(out, s.fg(RoleAccent).Render("│")+s.space(1)+line+s.space(inner-lipgloss.Width(line))+s.space(1)+s.fg(RoleAccent).Render("│"))
	}
	return append(out, m.border("╰", "╯", ""))
}

// border is the top or bottom border of the panel, with the title on the
// left (spec section 10.0).
func (m Model) border(left, right, title string) string {
	s := m.st
	line := s.fg(RoleAccent)
	if title == "" {
		return line.Render(left + strings.Repeat("─", max(m.opts.Width-2, 0)) + right)
	}
	start := line.Render(left+"─") + s.space(1) + title + s.space(1)
	return start + line.Render(strings.Repeat("─", max(m.opts.Width-lipgloss.Width(start)-1, 0))+right)
}

// eventRow is one row of the table.
func (m Model) eventRow(ev store.Event) string {
	s := m.st
	texts := []string{ev.At.Local().Format("15:04:05"), ev.Type, ticketRef(ev.Ticket), actorName(ev.Actor), ""}
	roles := []Role{RoleTextDim, RoleText, RoleAccent, RoleText, RoleText}
	var out []string
	for i, c := range eventColumns {
		out = append(out, s.fg(roles[i]).Render(cell(texts[i], c.width)))
	}
	return strings.Join(out, "")
}

// cell is text padded to width columns, cut to leave a space before the
// next column; a width of 0 keeps the text as it is.
func cell(text string, width int) string {
	if width == 0 {
		return text
	}
	r := []rune(text)
	if len(r) >= width {
		r = append(r[:width-2], '…')
	}
	return string(r) + strings.Repeat(" ", width-len(r))
}

// truncate cuts a styled line to width columns.
func truncate(line string, width int) string {
	if lipgloss.Width(line) <= width {
		return line
	}
	return lipgloss.NewStyle().MaxWidth(width).Render(line)
}

// ticketRef is the short ticket reference of docs/tui/events.png:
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
