package tui

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// tabNames are the screens of spec section 10, keys 1-4.
var tabNames = [...]string{"Agents", "Tickets", "Events", "Decisions"}

// tabTickets is the index of the Tickets screen in tabNames.
const tabTickets = 1

// hint is a key and its label on the footer.
type hint struct{ key, label string }

// footers are the key hints of each screen, from docs/tui/mockups.html.
var footers = [len(tabNames)][]hint{
	{{"⏎", "ticket"}, {"l", "full log"}, {"s", "stop run"}, {"p", "pause ticket"}, {"/", "filter"}, {"P", "project"}},
	{{"⏎", "open"}, {"r", "resume"}, {"p", "pause"}, {"t", "retry"}, {"x", "cancel"}, {"o", "tracker"}, {"g", "PR"}, {"/", "filter"}, {"s", "sort"}},
	{{"/", "filter"}, {"f", "follow"}, {"⏎", "details"}, {"t", "go to ticket"}, {"c", "copy cursor"}},
	{{"⏎", "open in Slack"}, {"o", "tracker"}, {"g", "PR"}, {"b", "raise budget"}, {"t", "retry"}, {"/", "filter"}},
}

// meterCells is the width of the budget meter.
const meterCells = 10

// header is the top line of docs/tui/agents.png: the istari chip, the
// project and its repositories on the left, the tabs in the middle, the
// counters and the spend of the day on the right (spec section 10).
func (m Model) header() string {
	s := m.st
	st := m.status()
	left := s.chip(RoleBg, RoleAccent, "istari") + s.space(1) +
		s.fg(RoleText).Bold(true).Render(st.Project) + s.space(1) +
		s.fg(RoleTextDim).Render(strings.Join(st.Repos, " · "))

	var tabs []string
	for i, name := range tabNames {
		label := fmt.Sprintf(" %d %s ", i+1, name)
		style := s.fg(RoleTextDim)
		if i == m.tab {
			// The active tab is accent (spec section 10.6); bold and
			// underline mark it without color too.
			style = s.fg(RoleAccent).Bold(true).Underline(true)
		}
		tab := style.Render(label)
		if i == len(tabNames)-1 && st.Waiting > 0 {
			tab = style.Render(label) + s.fg(RoleWarn).Bold(true).Render(strconv.Itoa(st.Waiting)) + style.Render(" ")
		}
		tabs = append(tabs, tab)
	}
	middle := strings.Join(tabs, s.space(1))

	right := s.fg(RoleOK).Render("●") + s.fg(RoleText).Render(fmt.Sprintf(" %d running", st.Running)) + s.space(2) +
		s.fg(RoleWarn).Render("◐") + s.fg(RoleText).Render(fmt.Sprintf(" %d on hold", st.OnHold)) + s.space(2)
	switch sp := st.Spend; {
	case sp != nil && sp.Budget > 0:
		right += s.fg(RoleTextDim).Render("$"+money(sp.Spent)+" / $"+money(sp.Budget)) + s.space(1) + m.meter(sp.Spent/sp.Budget)
	case sp != nil:
		// A daily budget of 0 is no cap (spec section 7.5): no meter.
		right += s.fg(RoleTextDim).Render("$" + money(sp.Spent))
	default:
		right += s.fg(RoleTextDim).Render("$—")
	}

	gap := max(m.opts.Width-lipgloss.Width(left)-lipgloss.Width(middle)-lipgloss.Width(right), 2)
	return left + s.space(gap/2) + middle + s.space(gap-gap/2) + right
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
	for _, h := range footers[m.tab] {
		hints = append(hints, m.hint(h))
	}
	left := strings.Join(hints, s.space(2))
	right := m.hint(hint{"?", "help"})
	return left + s.space(m.opts.Width-lipgloss.Width(left)-lipgloss.Width(right)) + right
}

// globalKeys work on every screen (spec section 10).
var globalKeys = []hint{
	{"1-4", "switch tab"}, {"P", "switch project"}, {"T", "next theme"},
	{"?", "help"}, {"esc", "close help"}, {"q", "quit"},
}

// helpLines is the full list of keys that ? opens (spec section 10.0):
// the keys of every screen, then the keys of the current screen.
func (m Model) helpLines() []string {
	s := m.st
	title := func(t string) string { return s.space(2) + s.fg(RoleText).Bold(true).Render(t) }
	key := func(h hint) string {
		return s.space(2) + s.fg(RoleAccent).Bold(true).Render(fmt.Sprintf("%-5s", h.key)) + s.space(1) + s.fg(RoleText).Render(h.label)
	}
	out := []string{"", title("Keys")}
	for _, h := range globalKeys {
		out = append(out, key(h))
	}
	out = append(out, "", title(tabNames[m.tab]))
	for _, h := range footers[m.tab] {
		out = append(out, key(h))
	}
	return out
}

// hint is a key on a chip and its label.
func (m Model) hint(h hint) string {
	return m.st.chip(RoleText, RoleSurface, h.key) + m.st.fg(RoleTextDim).Render(" "+h.label)
}
