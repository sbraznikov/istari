package tui

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/sbraznikov/istari/internal/core"
)

// tabNames are the screens of spec section 10, keys 1-3.
var tabNames = [...]string{"Agents", "Tickets", "Decisions"}

// The indexes of the screens in tabNames.
const (
	tabAgents    = 0
	tabTickets   = 1
	tabDecisions = 2
)

// hint is a key and its label on the footer.
type hint struct{ key, label string }

// footers are the key hints of each screen, from docs/tui/mockups.html.
var footers = [len(tabNames)][]hint{
	{{"⏎", "ticket"}, {"f", "filter"}, {"n", "Needs You"}, {"s", "sort"}, {"/", "search"}, {"P", "project"}},
	{{"⏎", "open"}, {"r", "resume"}, {"p", "pause"}, {"t", "retry"}, {"x", "cancel"}, {"o", "tracker"}, {"g", "PR"}, {"/", "filter"}, {"s", "sort"}},
	{{"a", "approve"}, {"r", "reject"}, {"g", "PR"}, {"u", "unhold"}, {"t", "retry"}, {"esc", "cancel"}, {"/", "filter"}},
}

// helpOnly are the keys of each screen that the help lists after the
// footer keys: the footer of the mockup has no room for them.
var helpOnly = [len(tabNames)][]hint{
	{{"arrows / hjkl", "navigate cards"}, {"Tab / Shift+Tab", "next / previous column"}, {"S", "stop active run"}, {"H", "History"}, {"p", "pause ticket"}, {"l", "full log in detail"}, {"a", "answer or approve"}, {"r", "resume or reject"}, {"u / U", "unhold / unhold budget anyway"}, {"t", "retry"}, {"x", "cancel ticket"}, {"b", "change size"}, {"o", "tracker"}, {"g", "PR"}, {"ctrl+d / ctrl+u", "scroll detail"}, {"pgdown / pgup", "page detail"}},
	{{"ctrl+d / ctrl+u", "scroll ticket preview"}, {"pgdown / pgup", "page ticket preview"}, {"j / k", "scroll full-screen preview"}},
	{{"o", "tracker"}},
}

// meterCells is the width of the budget meter.
const meterCells = 10

// header is the top line of docs/tui/agents.png: the istari chip, the
// project and its repositories on the left, the tabs in the middle, the
// counters and the spend of the day on the right (spec section 10). The
// line is never wider than the terminal: when the parts do not fit, the left
// part gets shorter first, then the budget meter goes. The tabs, the
// counters and the spend stay.
func (m Model) header() string {
	st := m.status()
	middle := m.tabs(st)
	if m.tab == tabAgents {
		middle = m.st.fg(RoleWarn).Bold(true).Render(fmt.Sprintf("Board · Needs you %d", len(m.needsYou())))
	}
	counters, meter := m.counters(st)
	if m.pollFailure != "" {
		warning := m.st.fg(RoleErr).Render("daemon not available · last data " + m.lastData.UTC().Format("15:04:05"))
		if lipgloss.Width(warning)+lipgloss.Width(middle)+lipgloss.Width(counters)+4 <= m.opts.Width {
			middle = warning + m.st.space(2) + middle
		} else {
			// The connection failure has priority in a narrow terminal.
			middle = warning
		}
	}
	room := m.opts.Width - lipgloss.Width(middle) - lipgloss.Width(counters) - 2
	right := counters
	if lipgloss.Width(meter) <= room {
		right += meter
		room -= lipgloss.Width(meter)
	}
	left := m.brand(st, room)

	gap := max(m.opts.Width-lipgloss.Width(left)-lipgloss.Width(middle)-lipgloss.Width(right), 2)
	line := left + m.st.space(gap/2) + middle + m.st.space(gap-gap/2) + right
	if m.opts.Width > 0 && lipgloss.Width(line) > m.opts.Width {
		// The last bound, when even the tabs and the counters do not fit.
		line = lipgloss.NewStyle().MaxWidth(m.opts.Width).Render(line)
	}
	return line
}

// brand is the left part of the header: the istari chip, the project and
// its repositories, in at most room cells. It shortens the repositories
// first, then the project, then drops the chip.
func (m Model) brand(st Status, room int) string {
	s := m.st
	chip := s.chip(RoleBg, RoleAccent, "istari")
	repos := strings.Join(st.Repos, " · ")
	project := st.Project
	if full := lipgloss.Width(chip) + 1 + lipgloss.Width(project) + 1 + lipgloss.Width(repos); full <= room {
		return chip + s.space(1) + s.fg(RoleText).Bold(true).Render(project) + s.space(1) + s.fg(RoleTextDim).Render(repos)
	}
	project = shorten(project, room-lipgloss.Width(chip)-1)
	repos = shorten(repos, room-lipgloss.Width(chip)-1-lipgloss.Width(project)-1)
	switch {
	case project == "" && lipgloss.Width(chip) > room:
		return ""
	case project == "":
		return chip
	case repos == "":
		return chip + s.space(1) + s.fg(RoleText).Bold(true).Render(project)
	}
	return chip + s.space(1) + s.fg(RoleText).Bold(true).Render(project) + s.space(1) + s.fg(RoleTextDim).Render(repos)
}

// shorten fits text in n cells: it cuts the end and marks the cut with
// "…". There is no text when fewer than 2 cells are free.
func shorten(text string, n int) string {
	if lipgloss.Width(text) <= n {
		return text
	}
	if n < 2 {
		return ""
	}
	runes := []rune(text)
	for len(runes) > 0 && lipgloss.Width(string(runes))+1 > n {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

// tabs are the middle part of the header: the screens, the active one
// marked, and the Decisions number.
func (m Model) tabs(st Status) string {
	s := m.st
	var tabs []string
	for i, name := range tabNames {
		label := fmt.Sprintf(" %d %s ", i+1, name)
		style := s.fg(RoleTextDim)
		if i == m.tab {
			// The active tab is accent (spec section 10.5); bold and
			// underline mark it without color too.
			style = s.fg(RoleAccent).Bold(true).Underline(true)
		}
		tab := style.Render(label)
		if i == tabDecisions && len(st.Waiting) > 0 {
			tab = style.Render(label) + s.fg(RoleWarn).Bold(true).Render(strconv.Itoa(len(st.Waiting))) + style.Render(" ")
		}
		tabs = append(tabs, tab)
	}
	return strings.Join(tabs, s.space(1))
}

// counters are the right part of the header: the running and held counts
// and the spend of the day. meter is the budget meter after the spend, or
// empty when the spend is unknown or the daily budget has no cap.
func (m Model) counters(st Status) (counters, meter string) {
	s := m.st
	blocked := 0
	for _, row := range st.Tickets {
		if m.blocked(row) {
			blocked++
		}
	}
	right := s.fg(RoleText).Render(fmt.Sprintf("%d/%d slots · %d blocked · %d done today  ", st.Running, len(m.opts.Agents.Slots), blocked, st.DoneToday))
	switch sp := st.Spend; {
	case sp != nil && sp.Budget > 0:
		return right + s.fg(RoleTextDim).Render("$"+money(sp.Spent)+" / $"+money(sp.Budget)), s.space(1) + m.meter(sp.Spent/sp.Budget)
	case sp != nil:
		// A daily budget of 0 is no cap (spec section 7.5): no meter.
		return right + s.fg(RoleTextDim).Render("$"+money(sp.Spent)), ""
	default:
		return right + s.fg(RoleTextDim).Render("$—"), ""
	}
}

// meter is the budget spend indicator: filled cells "━" for the share
// spent, so that it reads without color too; red when the budget is spent.
func (m Model) meter(share float64) string {
	filled := min(max(int(math.Round(share*meterCells)), 0), meterCells)
	color := RoleOK
	if share >= 1 {
		color = RoleErr
	}
	return m.st.fg(color).Render(strings.Repeat("━", filled)) + m.st.fg(RoleBorder).Render(strings.Repeat("─", meterCells-filled))
}

// money shows whole dollars without cents: "$50", "$18.40".
func money(v float64) string {
	if v == math.Trunc(v) {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// footer is the bottom line: the key hints of the screen on the left and
// "? help" on the right (spec section 10.0).
func (m Model) footer() string {
	s := m.st
	var hints []string
	keys := footers[m.tab]
	if m.fullPreview && m.log == nil && !m.help {
		keys = []hint{{"↑↓", "scroll"}, {"esc", "board"}, {"J", "journal"}, {"o", "ticket"}, {"l", "log"}, {"a", "answer"}, {"A", "answers"}, {"R", "runs"}}
	}
	for _, h := range keys {
		if m.tab == tabAgents {
			switch h.key {
			case "s":
				h.label = "sort " + []string{"priority", "age", "last activity"}[m.sortBy]
			case "f":
				h.label = "filter " + []string{"All", "Running", "Needs You", "Blocked", "Paused"}[m.boardFilter]
			}
		}
		hints = append(hints, m.hint(h))
	}
	left := m.actionFooter(strings.Join(hints, s.space(2)))
	right := m.hint(hint{"?", "help"})
	if lipgloss.Width(left)+lipgloss.Width(right) > m.opts.Width {
		left = lipgloss.NewStyle().MaxWidth(max(m.opts.Width-lipgloss.Width(right), 0)).Render(left)
	}
	return left + s.space(m.opts.Width-lipgloss.Width(left)-lipgloss.Width(right)) + right
}

// globalKeys work on every screen (spec section 10).
var globalKeys = []hint{
	{"P", "switch project"}, {"T", "next theme"},
	{"?", "help"}, {"esc", "close help"}, {"q", "quit"},
}

// helpLines is the help that ? opens (spec section 10.0): the keys of
// every screen, the keys of the current screen, then the legend.
func (m Model) helpLines() []string {
	s := m.st
	title := m.helpTitle
	key := func(h hint) string {
		return s.space(2) + s.fg(RoleAccent).Bold(true).Render(fmt.Sprintf("%-5s", h.key)) + s.space(1) + s.fg(RoleText).Render(h.label)
	}
	out := []string{"", title("Keys")}
	for _, h := range globalKeys {
		out = append(out, key(h))
	}
	out = append(out, "", title("Board"))
	for _, h := range append(slices.Clone(footers[m.tab]), helpOnly[m.tab]...) {
		out = append(out, key(h))
	}
	out = append(out, key(hint{"R", "expand run history in detail"}))
	out = append(out, key(hint{"[ / ]", "select a recorded run; l opens its log"}))
	out = append(out, key(hint{"d", "open PR diff"}))
	out = append(out, key(hint{"e", "multiline answer · Tab select · v mark · q quote · c comment · Ctrl+S preview"}))
	out = append(out, key(hint{"J / A", "toggle journal / previous answers"}))
	return append(out, m.legendLines()...)
}

// helpTitle is the title of a section of the help.
func (m Model) helpTitle(t string) string {
	return m.st.space(2) + m.st.fg(RoleText).Bold(true).Render(t)
}

// legendSymbols are the symbols of spec section 10 and their meanings.
var legendSymbols = []hint{
	{"●", "run in progress"}, {"○", "slot free"}, {"◐", "ticket on hold"},
	{"·", "task in the queue"}, {"★", "recommended option"},
	{"stage bar", "how far a ticket is in the pipeline"},
	{"lease bar", "how much of an agent's lease remains"},
}

// legendColors are the color roles that carry a meaning (spec section 10.0).
var legendColors = []struct {
	role    Role
	meaning string
}{
	{RoleOK, "in progress or done"},
	{RoleWarn, "waiting for a human"},
	{RoleErr, "failure or limit"},
	{RoleReview, "review"},
	{RoleAccent, "tickets and focus"},
}

// legendLines is the legend of the help (spec section 10.0): the ticket
// states and holds with their core texts (spec section 4.1), the symbols
// and the color roles, one line each.
func (m Model) legendLines() []string {
	s := m.st
	title := m.helpTitle
	row := func(role Role, name, text string) string {
		return s.space(2) + s.fg(role).Bold(true).Render(fmt.Sprintf("%-19s", name)) + s.space(1) + s.fg(RoleTextDim).Render(text)
	}
	out := []string{"", title("Legend"), "", title("States")}
	for _, st := range core.States() {
		out = append(out, row(RoleText, string(st), core.StateText(st)))
	}
	out = append(out, "", title("Holds"))
	for _, r := range core.HoldReasons() {
		out = append(out, row(RoleWarn, r, core.HoldText(r)))
	}
	out = append(out, "", title("Symbols"))
	for _, h := range legendSymbols {
		out = append(out, row(RoleText, h.key, h.label))
	}
	out = append(out, "", title("Colors"))
	for _, c := range legendColors {
		out = append(out, row(c.role, string(c.role), c.meaning))
	}
	return out
}

// hint is a key on a chip and its label.
func (m Model) hint(h hint) string {
	return m.st.chip(RoleText, RoleSurface, h.key) + m.st.fg(RoleTextDim).Render(" "+h.label)
}
