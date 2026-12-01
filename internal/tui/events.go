package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// The indexes of the screens in tabNames.
const (
	tabTickets = 1
	tabEvents  = 2
)

// keptEvents is the number of newest events that the Events screen keeps.
const keptEvents = 1000

// eventLog is the state of the Events screen (spec section 10.3).
type eventLog struct {
	// events are the events read, in the order of the log.
	events []store.Event
	// after is the cursor of the last event read.
	after store.Cursor
	// selected is the row of the selected event, 0 is the top row.
	selected int
	// filter is the text of the filter line; typing reports whether keys
	// go to it.
	filter string
	typing bool
	// paused reports whether follow mode is off: new events are not read.
	paused bool
	// chain is the number of the chain of reads; f starts a new chain and
	// the messages of an older chain are dropped.
	chain int
	// details reports whether the details of the selected event are open.
	details bool
	// failed reports whether the failure under the header is of the last
	// read: the next good read clears it.
	failed bool
}

// eventsMsg is the result of one read of the log.
type eventsMsg struct {
	// chain is the chain of reads that the read is part of.
	chain  int
	events []store.Event
	err    error
}

// loadEvents reads the events after the last one read; nil without
// Options.Events.
func (m Model) loadEvents() tea.Cmd {
	read, after, chain := m.opts.Events, m.log.after, m.log.chain
	if read == nil {
		return nil
	}
	return func() tea.Msg {
		evs, err := read(after)
		return eventsMsg{chain: chain, events: evs, err: err}
	}
}

// followEvery is the time between two reads in follow mode: a new event
// appears within a second (ticket #46).
const followEvery = 500 * time.Millisecond

// followMsg asks for the next read of the chain in follow mode.
type followMsg struct{ chain int }

// eventsRead adds the events of a read to the log of the screen. The
// selection stays on its event; in follow mode the next read comes after
// followEvery.
func (m Model) eventsRead(msg eventsMsg) (Model, tea.Cmd) {
	if msg.chain != m.log.chain {
		// f started a new chain of reads: its read gives these events.
		return m, nil
	}
	switch {
	case msg.err != nil:
		m.failure, m.log.failed = fmt.Sprintf("events not read: %v", msg.err), true
	case m.log.failed:
		m.failure, m.log.failed = "", false
	}
	if len(msg.events) > 0 {
		if m.log.selected > 0 {
			f := parseFilter(m.log.filter)
			for _, ev := range msg.events {
				if f.matches(ev) {
					m.log.selected++
				}
			}
		}
		all := append(m.log.events, msg.events...)
		m.log.events = all[max(len(all)-keptEvents, 0):]
		m.log.after = msg.events[len(msg.events)-1].Cursor
		m = m.selectEvent(0)
	}
	switch {
	case m.log.paused:
		return m, nil
	case len(msg.events) > 0:
		// A read gives one page: the next page may wait already.
		return m, m.loadEvents()
	}
	chain := m.log.chain
	return m, tea.Tick(followEvery, func(time.Time) tea.Msg { return followMsg{chain: chain} })
}

// follow reads the log again, unless follow mode is off.
func (m Model) follow() (Model, tea.Cmd) {
	if m.log.paused {
		return m, nil
	}
	return m, m.loadEvents()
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
	head := make([]string, len(eventColumns))
	for i, c := range eventColumns {
		head[i] = c.title
	}
	var rows []string
	if ev, ok := m.selectedEvent(); ok && m.log.details {
		rows = m.detailLines(ev)
	} else {
		rows = []string{m.filterRow(), m.inside("", RoleBg), m.tableRow(head, []lipgloss.Style{s.fg(RoleTextDim)}, RoleBg, "")}
		// The table scrolls so that the selected row stays in view: the
		// panel less its two borders and the three lines above the table.
		top := max(m.log.selected-max(height-2-len(rows), 1)+1, 0)
		for i, ev := range m.shown()[top:] {
			rows = append(rows, m.eventRow(ev, top+i == m.log.selected))
		}
	}

	edge := s.fg(RoleAccent).Render("│")
	following := s.fg(RoleOK).Render("●") + s.fg(RoleTextDim).Render(" following")
	if m.log.paused {
		following = s.fg(RoleTextDim).Render("○ paused")
	}
	out := []string{m.border("╭", "╮", s.fg(RoleAccent).Bold(true).Render("Events"), following)}
	for i := range max(height-2, 0) {
		line := m.inside("", RoleBg)
		if i < len(rows) {
			line = rows[i]
		}
		out = append(out, edge+line+edge)
	}
	return append(out, m.border("╰", "╯", "", ""))
}

// eventsKey handles a key of the Events screen; ok reports whether the
// key is one of the screen. While the filter is typed, every key except
// ctrl+c is of the filter.
func (m Model) eventsKey(msg tea.KeyMsg) (next Model, cmd tea.Cmd, ok bool) {
	if m.log.typing {
		return m.filterKey(msg), nil, msg.Type != tea.KeyCtrlC
	}
	switch msg.String() {
	case "j", "down":
		return m.selectEvent(1), nil, true
	case "k", "up":
		return m.selectEvent(-1), nil, true
	case "/":
		m.log.typing = true
		return m, nil, true
	case "f":
		m.log.paused = !m.log.paused
		m.log.chain++
		next, cmd := m.follow()
		return next, cmd, true
	case "t":
		if ev, ok := m.selectedEvent(); ok && ev.Ticket != "" {
			m.ticket, m.tab = ev.Ticket, tabTickets
		}
		return m, nil, true
	case "c":
		return m.copyCursor(), nil, true
	case "enter":
		_, m.log.details = m.selectedEvent()
		return m, nil, true
	case "esc":
		if m.log.details {
			m.log.details = false
			return m, nil, true
		}
	}
	return m, nil, false
}

// selectedEvent is the event of the selected row; ok is false when the
// table is empty.
func (m Model) selectedEvent() (ev store.Event, ok bool) {
	shown := m.shown()
	if m.log.selected >= len(shown) {
		return store.Event{}, false
	}
	return shown[m.log.selected], true
}

// copyCursor puts the cursor of the selected event on the clipboard; a
// failure shows under the header.
func (m Model) copyCursor() Model {
	ev, ok := m.selectedEvent()
	if !ok || m.opts.Copy == nil {
		return m
	}
	m.failure = ""
	if err := m.opts.Copy(string(ev.Cursor)); err != nil {
		m.failure = fmt.Sprintf("cursor %s not copied: %v", ev.Cursor, err)
	}
	return m
}

// filterKey edits the filter: each key narrows or widens the table at
// once. esc and ⏎ end the typing and keep the filter.
func (m Model) filterKey(msg tea.KeyMsg) Model {
	switch msg.Type {
	case tea.KeyRunes, tea.KeySpace:
		m.log.filter += string(msg.Runes)
	case tea.KeyBackspace:
		if r := []rune(m.log.filter); len(r) > 0 {
			m.log.filter = string(r[:len(r)-1])
		}
	case tea.KeyEsc, tea.KeyEnter:
		m.log.typing = false
		return m
	default:
		return m
	}
	m.log.selected = 0
	return m
}

// shown are the events of the table that the filter matches, newest
// first.
func (m Model) shown() []store.Event {
	f := parseFilter(m.log.filter)
	var out []store.Event
	for i := len(m.log.events) - 1; i >= 0; i-- {
		if ev := m.log.events[i]; f.matches(ev) {
			out = append(out, ev)
		}
	}
	return out
}

// eventFilter is the filter of the Events screen (spec section 10.3): the
// words "project:<name>", "ticket:<ref>" and "type:<prefix>,<prefix>"
// narrow by their field, each by a prefix; any other word must be part of
// a column of the row.
type eventFilter struct {
	project, ticket string
	types           []string
	words           []string
}

func parseFilter(text string) eventFilter {
	var f eventFilter
	for _, word := range strings.Fields(text) {
		key, value, ok := strings.Cut(word, ":")
		if !ok {
			key = ""
		}
		switch key {
		case "project":
			f.project = value
		case "ticket":
			f.ticket = value
		case "type":
			for _, t := range strings.Split(value, ",") {
				if t != "" {
					f.types = append(f.types, t)
				}
			}
		default:
			f.words = append(f.words, strings.ToLower(word))
		}
	}
	return f
}

// matches reports whether the filter lets ev through.
func (f eventFilter) matches(ev store.Event) bool {
	if !strings.HasPrefix(ev.Project, f.project) {
		return false
	}
	if !strings.HasPrefix(ticketRef(ev.Ticket), f.ticket) && !strings.HasPrefix(ev.Ticket, f.ticket) {
		return false
	}
	if len(f.types) > 0 && !slices.ContainsFunc(f.types, func(p string) bool { return strings.HasPrefix(ev.Type, p) }) {
		return false
	}
	if len(f.words) == 0 {
		return true
	}
	row := strings.ToLower(strings.Join(eventTexts(ev), " "))
	for _, w := range f.words {
		if !strings.Contains(row, w) {
			return false
		}
	}
	return true
}

// filterChips are the words of the filter as chips: "type:task,ticket" is
// "type: task, ticket", as in docs/tui/events.png.
func filterChips(text string) []string {
	var out []string
	for _, word := range strings.Fields(text) {
		if key, value, ok := strings.Cut(word, ":"); ok {
			word = key + ": " + strings.ReplaceAll(value, ",", ", ")
		}
		out = append(out, word)
	}
	return out
}

// filterRow is the line of the filter: "/", the chips and, while the
// filter is typed, the cursor.
func (m Model) filterRow() string {
	s := m.st
	line := s.fg(RoleTextDim).Render("/")
	for _, c := range filterChips(m.log.filter) {
		line += s.space(1) + s.chip(RoleText, RoleSurface, c)
	}
	if m.log.typing {
		line += s.space(1) + s.fg(RoleAccent).Render("▍")
	}
	since := m.opts.Clock().Add(-time.Hour)
	n := 0
	for _, ev := range m.shown() {
		if ev.At.After(since) {
			n++
		}
	}
	noun := "events"
	if n == 1 {
		noun = "event"
	}
	count := s.fg(RoleTextDim).Render(fmt.Sprintf("%d %s in the last hour", n, noun))
	// The content of a line is the panel width less the two borders and
	// the two margins.
	gap := m.opts.Width - 4 - lipgloss.Width(line) - lipgloss.Width(count)
	return m.inside(line+s.space(gap)+count, RoleBg)
}

// selectEvent moves the selection by d rows, within the table.
func (m Model) selectEvent(d int) Model {
	m.log.selected = min(max(m.log.selected+d, 0), max(len(m.shown())-1, 0))
	return m
}

// inside is a line between the side borders of the panel: a space on each
// side and the content, on the background bg.
func (m Model) inside(content string, bg Role) string {
	width := max(m.opts.Width-2, 0)
	line := truncate(m.st.on(RoleText, bg).Render(" ")+content, width-1)
	return line + m.st.on(RoleText, bg).Render(strings.Repeat(" ", max(width-lipgloss.Width(line), 0)))
}

// tableRow is a row of the table: the texts in their columns, each in its
// style, and then tail; the last style is for the remaining columns.
func (m Model) tableRow(texts []string, styles []lipgloss.Style, bg Role, tail string) string {
	var b strings.Builder
	for i, c := range eventColumns {
		b.WriteString(styles[min(i, len(styles)-1)].Render(cell(texts[i], c.width)))
	}
	return m.inside(b.String()+tail, bg)
}

// border is the top or bottom border of the panel, with the title on the
// left and the counter on the right (spec section 10.0); "" leaves out a
// label.
func (m Model) border(left, right, title, counter string) string {
	s := m.st
	line := s.fg(RoleAccent)
	start, end := line.Render(left), line.Render(right)
	if title != "" {
		start = line.Render(left+"─") + s.space(1) + title + s.space(1)
	}
	if counter != "" {
		end = s.space(1) + counter + s.space(1) + line.Render("─"+right)
	}
	return start + line.Render(strings.Repeat("─", max(m.opts.Width-lipgloss.Width(start)-lipgloss.Width(end), 0))) + end
}

// eventRow is one row of the table. The selected row has the surface fill and a bold type (spec section
// 10.0); a housekeeping row is dimmed except its ticket (spec section
// 10.3).
func (m Model) eventRow(ev store.Event, selected bool) string {
	bg := RoleBg
	if selected {
		bg = RoleSurface
	}
	text, actor := RoleText, RoleText
	if ev.Actor == "system" {
		actor = RoleTextDim
	}
	typ := typeRole(ev.Type)
	if typ == RoleTextDim {
		text, actor = RoleTextDim, RoleTextDim
	}
	on := m.st.on
	texts := eventTexts(ev)
	var tail string
	if d, ref := eventDetail(ev); ref != "" {
		texts[len(texts)-1], tail = d, on(RoleTextDim, bg).Render(refSep+ref)
	}
	return m.tableRow(texts, []lipgloss.Style{on(RoleTextDim, bg), on(typ, bg).Bold(selected), on(RoleAccent, bg), on(actor, bg), on(text, bg)}, bg, tail)
}

// refSep separates the DETAIL text from its commit.
const refSep = " · "

// eventTexts are the texts of the columns of ev.
func eventTexts(ev store.Event) []string {
	d, ref := eventDetail(ev)
	if ref != "" {
		d += refSep + ref
	}
	return []string{ev.At.UTC().Format("15:04:05"), ev.Type, ticketRef(ev.Ticket), actorName(ev.Actor), d}
}

// eventDetail is the DETAIL column: a short text for each type of
// docs/tui/events.png and ref, a commit that shows dimmed after it; else
// the fields of the payload as key=value, sorted by key.
func eventDetail(ev store.Event) (text, ref string) {
	if kind, ok := entryKind(ev.Type); ok {
		var e journal.Entry
		if json.Unmarshal(ev.Payload, &e) == nil {
			if text, ref, ok := entryDetail(kind, e); ok {
				return text, ref
			}
		}
	}
	var p map[string]any
	if json.Unmarshal(ev.Payload, &p) != nil {
		// A payload that is not an object shows as it is.
		return string(ev.Payload), ""
	}
	switch ev.Type {
	case "ticket.transitioned":
		if from, to := p["from"], p["to"]; from != nil && to != nil {
			return fmt.Sprintf("%v → %v", from, to), ""
		}
	case "task.claimed", "task.renewed":
		var until time.Time
		if s, ok := p["lease_until"].(string); ok && until.UnmarshalText([]byte(s)) == nil {
			return "lease +" + shortDuration(until.Sub(ev.At)), ""
		}
	case "task.expired":
		return "lease lost, task back to ready", ""
	case "ticket.hold_set":
		if reason, ok := p["reason"].(string); ok {
			return "on hold: " + strings.ReplaceAll(reason, "_", " "), ""
		}
	}
	return payloadFields(p), ""
}

// entryKind is the kind of the journal entry that an event of type typ
// records: the log names it "journal.<kind>", docs/tui/events.png
// "ticket.<kind>".
func entryKind(typ string) (journal.Kind, bool) {
	for _, prefix := range []string{journal.EventPrefix, "ticket."} {
		if kind, ok := strings.CutPrefix(typ, prefix); ok {
			return journal.Kind(kind), true
		}
	}
	return "", false
}

// entryDetail is the DETAIL text of a journal entry; ok is false for a
// kind without its own text or an entry without its part.
func entryDetail(kind journal.Kind, e journal.Entry) (text, ref string, ok bool) {
	switch {
	case kind == journal.Checkpoint && e.Checkpoint != nil:
		c := e.Checkpoint
		return c.Done, c.Commit[:min(len(c.Commit), 7)], true
	case kind == journal.Plan && e.Plan != nil:
		return fmt.Sprintf("%d slices, %d seams", len(e.Plan.Slices), len(e.Plan.Seams)), "", true
	case kind == journal.Decision && e.Decision != nil:
		d := e.Decision
		switch d.Status {
		case "proposed":
			return fmt.Sprintf("%d options, recommends %s", len(d.Options), d.Recommended), "", true
		case "chosen":
			for _, o := range d.Options {
				if o.Letter == d.Chosen {
					return fmt.Sprintf("option %s, %s", o.Letter, o.Gist), "", true
				}
			}
			return "option " + d.Chosen, "", true
		}
		return d.Status, "", true
	case kind == journal.Question, kind == journal.Answer, kind == journal.Assumption:
		return e.Text, "", true
	}
	return "", "", false
}

// shortDuration is d as "5m" or "10m30s": without the zero parts of
// time.Duration.String.
func shortDuration(d time.Duration) string {
	s := d.Round(time.Second).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// payloadFields are the fields of a payload as key=value, sorted by key.
func payloadFields(p map[string]any) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(p)) {
		v, ok := p[k].(string)
		if !ok {
			b, _ := json.Marshal(p[k]) // a value decoded from JSON encodes again
			v = string(b)
		}
		out = append(out, k+"="+v)
	}
	return strings.Join(out, " ")
}

// detailLines are the details of ev that ⏎ opens: every field, then the
// payload, indented.
func (m Model) detailLines(ev store.Event) []string {
	s := m.st
	field := func(name, value string) string {
		return m.inside(s.fg(RoleTextDim).Render(fmt.Sprintf("%-9s", name))+s.fg(RoleText).Render(value), RoleBg)
	}
	out := []string{
		m.inside("", RoleBg),
		field("cursor", string(ev.Cursor)),
		field("type", ev.Type),
		field("at", ev.At.UTC().Format(time.RFC3339)),
		field("actor", ev.Actor),
		field("project", ev.Project),
		field("ticket", ev.Ticket),
		field("task", ev.Task),
		field("run", ev.Run),
	}
	if len(ev.Payload) == 0 {
		return out
	}
	out = append(out, m.inside("", RoleBg), m.inside(s.fg(RoleTextDim).Render("payload"), RoleBg))
	var b bytes.Buffer
	if json.Indent(&b, ev.Payload, "", "  ") != nil {
		// The store keeps valid JSON; show anything else as it is.
		b.Reset()
		b.Write(ev.Payload)
	}
	for _, l := range strings.Split(b.String(), "\n") {
		out = append(out, m.inside(s.fg(RoleText).Render("  "+l), RoleBg))
	}
	return out
}

// typeRoles are the colors of event types by meaning (spec sections 10.0
// and 10.6, docs/tui/mockups.html). Housekeeping, the lease renewal, is
// text_dim.
var typeRoles = map[string]Role{
	"ticket.checkpoint":       RoleOK,
	"task.completed":          RoleOK,
	"run.completed":           RoleOK,
	"task.claimed":            RoleAccent,
	"ticket.transitioned":     RoleReview,
	"ticket.plan":             RoleReview,
	"ticket.plan_created":     RoleReview,
	"ticket.hold_set":         RoleWarn,
	"ticket.question":         RoleInfo,
	"ticket.answer":           RoleInfo,
	"ticket.refined":          RoleInfo,
	"ticket.assumption":       RoleNote,
	"task.expired":            RoleErr,
	"task.failed":             RoleErr,
	"task.attempts_exhausted": RoleErr,
	"task.revoked":            RoleErr,
	"run.rejected":            RoleErr,
	"harness.limited":         RoleErr,
	"task.renewed":            RoleTextDim,
}

// typeRole is the color role of an event type: by the type, then by its
// family; text for any other type. journal.<kind> has the role of
// ticket.<kind>.
func typeRole(typ string) Role {
	if kind, ok := strings.CutPrefix(typ, journal.EventPrefix); ok {
		typ = "ticket." + kind
	}
	if r, ok := typeRoles[typ]; ok {
		return r
	}
	if typ == "ticket.decision" || strings.HasPrefix(typ, "decision.") {
		return RoleWarn
	}
	return RoleText
}

// on is text in the color of role on the background of the role bg.
func (s styles) on(role, bg Role) lipgloss.Style {
	return s.fg(role).Background(s.color(bg))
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
