package tui_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/tui"
)

// ticketsScreen is the TUI on the Tickets tab with the open tickets rows of
// the project billing, 160 columns wide and 30 lines high.
func ticketsScreen(t *testing.T, rows ...tui.TicketRow) tui.Model {
	t.Helper()
	st := billing()
	st.Tickets = rows
	return press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}, Height: 30}), "2")
}

// refRe matches a short ticket reference: service#210.
var refRe = regexp.MustCompile(`[a-z]+#[0-9]+`)

// tableRefs returns the first ticket reference of each table line of the
// view, from the line under the column titles on.
func tableRefs(m tui.Model) []string {
	var out []string
	table := false
	for _, l := range lines(m) {
		if strings.Contains(l, "TICKET") {
			table = true
			continue
		}
		if !table {
			continue
		}
		// The left panel ends before column 108.
		if left := []rune(l); len(left) > 108 {
			l = string(left[:108])
		}
		if ref := refRe.FindString(l); ref != "" {
			out = append(out, ref)
		}
	}
	return out
}

func TestTheTicketsTableIsSortedByPriorityThenOldestFirst(t *testing.T) {
	t.Parallel()
	m := ticketsScreen(t,
		tui.TicketRow{Ref: "gh:acme/service#1", Title: "Default priority, newer", State: "ready", Age: 2 * time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#2", Title: "Urgent", Priority: "P0", State: "ready", Age: time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#3", Title: "High, newer", Priority: "P1", State: "ready", Age: 5 * time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#4", Title: "High, older", Priority: "P1", State: "ready", Age: 9 * time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#5", Title: "Low", Priority: "P3", State: "ready", Age: 30 * time.Hour},
		tui.TicketRow{Ref: "gh:acme/service#6", Title: "Normal, older", Priority: "P2", State: "ready", Age: 3 * time.Hour},
	)
	want := []string{"service#2", "service#4", "service#3", "service#6", "service#1", "service#5"}
	if got := tableRefs(m); !slices.Equal(got, want) {
		t.Errorf("table order = %v, want %v", got, want)
	}
}

func TestChildrenAreShownOnceUnderTheirParentAlsoFromAnotherRepository(t *testing.T) {
	t.Parallel()
	m := ticketsScreen(t,
		tui.TicketRow{Ref: "gh:acme/service#211", Title: "Use new report format", Priority: "P1", State: "in_progress", Age: 35 * time.Minute},
		tui.TicketRow{Ref: "gh:acme/service#198", Title: "Fix cache stampede", State: "in_review", Age: 15 * time.Minute},
		tui.TicketRow{
			Ref: "gh:acme/service#210", Title: "New report format", State: "in_progress", Age: 2 * time.Hour,
			// Children keep the order of the split, whatever their priority.
			Children: []string{"gh:o/core#57", "gh:acme/service#211"},
		},
		tui.TicketRow{Ref: "gh:o/core#57", Title: "Add format to component", State: "in_progress", Age: 40 * time.Minute},
	)
	want := []string{"service#210", "core#57", "service#211", "service#198"}
	if got := tableRefs(m); !slices.Equal(got, want) {
		t.Errorf("table order = %v, want %v", got, want)
	}
	view := strings.Join(lines(m), "\n")
	for _, mark := range []string{"├ core#57", "└ service#211"} {
		if !strings.Contains(view, mark) {
			t.Errorf("the view has no %q:\n%s", mark, view)
		}
	}
}

// stageRows are tickets in each open state, with a review round and holds.
func stageRows() []tui.TicketRow {
	return []tui.TicketRow{
		{Ref: "gh:acme/service#1", Title: "New", State: "new", Age: 1 * time.Hour},
		{Ref: "gh:acme/service#2", Title: "Ready", State: "ready", Age: 2 * time.Hour, Hold: "needs_input"},
		{Ref: "gh:acme/service#3", Title: "Planning", State: "planning", Age: 3 * time.Hour},
		{Ref: "gh:acme/service#4", Title: "In progress", State: "in_progress", Age: 4 * time.Hour, Hold: "budget_exceeded", Spent: 15},
		{Ref: "gh:acme/service#5", Title: "In review", State: "in_review", Age: 5 * time.Hour, Round: 2, Rounds: 3},
		{Ref: "gh:acme/service#6", Title: "Awaiting", State: "awaiting_approval", Age: 6 * time.Hour},
	}
}

// lineOf returns the line of the view that holds text.
func lineOf(t *testing.T, view, text string) string {
	t.Helper()
	for _, l := range strings.Split(view, "\n") {
		if strings.Contains(plain(l), text) {
			return l
		}
	}
	t.Fatalf("the view has no line with %q:\n%s", text, plain(view))
	return ""
}

func TestTheStageBarStateRoundAndHoldOfEachState(t *testing.T) {
	t.Parallel()
	view := strings.Join(lines(ticketsScreen(t, stageRows()...)), "\n")
	cases := map[string]*regexp.Regexp{
		"service#1": regexp.MustCompile(`━───── new +— `),
		"service#2": regexp.MustCompile(`━───── ready +◐ input `),
		"service#3": regexp.MustCompile(`━━──── planning +— `),
		"service#4": regexp.MustCompile(`━━━─── in_progress +◐ budget `),
		"service#5": regexp.MustCompile(`━━━━── in_review 2/3 +— `),
		"service#6": regexp.MustCompile(`━━━━━─ awaiting +— `),
	}
	for ref, want := range cases {
		if got := lineOf(t, view, ref+" "); !want.MatchString(got) {
			t.Errorf("row of %s = %q, want it to match %q", ref, got, want)
		}
	}
}

// signalTheme gives each role that the table shows a color of its own,
// with channels of 0 or 255 only, which every profile keeps exact.
func signalTheme() tui.Theme {
	return tui.Theme{Name: "signal", Colors: map[tui.Role]tui.Color{
		tui.RoleBg: "#000000", tui.RoleSurface: "#000000", tui.RoleText: "#ffffff", tui.RoleTextDim: "#ffffff",
		tui.RoleInfo: "#ffffff", tui.RoleNote: "#ffffff",
		tui.RoleOK: "#00ff00", tui.RoleAccent: "#0000ff", tui.RoleReview: "#ff00ff", tui.RoleWarn: "#ffff00",
		tui.RoleErr: "#ff0000", tui.RoleBorder: "#00ffff",
	}}
}

// signalRoles names the foreground colors of signalTheme.
var signalRoles = map[string]string{
	"38;2;0;255;0": "ok", "38;2;0;0;255": "accent", "38;2;255;0;255": "review", "38;2;255;255;0": "warn",
	"38;2;255;0;0": "err", "38;2;0;255;255": "border", "38;2;255;255;255": "text",
}

// roleRe matches an SGR sequence with a true color foreground, or a rune.
var roleRe = regexp.MustCompile("\x1b\\[[0-9;]*?(38;2;[0-9]+;[0-9]+;[0-9]+)[0-9;]*m|\x1b\\[[0-9;]*m|.")

// runeRoles returns the role of the foreground of each rune of line that
// is in runes, in order.
func runeRoles(line, runes string) []string {
	var out []string
	role := ""
	for _, m := range roleRe.FindAllStringSubmatch(line, -1) {
		switch {
		case m[1] != "":
			role = signalRoles[m[1]]
		case strings.HasPrefix(m[0], "\x1b"):
		case strings.Contains(runes, m[0]):
			out = append(out, role)
		}
	}
	return out
}

func TestTheStageBarAndTheHoldsUseTheColorRoles(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Tickets = stageRows()
	m := press(newModel(t, tui.Options{Theme: signalTheme(), Profile: tui.ProfileTrueColor, Projects: []tui.Status{st}, Height: 30}), "2")
	view := m.View()
	cases := map[string][]string{
		"service#1": {"accent", "border", "border", "border", "border", "border"},
		"service#2": {"ok", "border", "border", "border", "border", "border"},
		"service#3": {"ok", "accent", "border", "border", "border", "border"},
		"service#4": {"ok", "ok", "accent", "border", "border", "border"},
		"service#5": {"ok", "ok", "ok", "review", "border", "border"},
		"service#6": {"ok", "ok", "ok", "ok", "warn", "border"},
	}
	for ref, want := range cases {
		if got := runeRoles(lineOf(t, view, ref+" "), "━─"); !slices.Equal(got, want) {
			t.Errorf("stage bar of %s = %v, want %v", ref, got, want)
		}
	}
	if got := runeRoles(lineOf(t, view, "service#2 "), "◐"); !slices.Equal(got, []string{"warn"}) {
		t.Errorf("the hold sign of needs_input = %v, want warn", got)
	}
	// The budget hold and the spend that reached it are a limit: err.
	// The row has a "1" only in the spend 15.00.
	if got := runeRoles(lineOf(t, view, "service#4 "), "◐1"); !slices.Equal(got, []string{"err", "err"}) {
		t.Errorf("the budget hold and the spend 15.00 = %v, want err", got)
	}
}

func TestTheTicketsPanelCountsTheOpenTicketsByStateAndTheDoneOfToday(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Tickets = append(stageRows(), tui.TicketRow{Ref: "gh:acme/service#7", Title: "Second ready", State: "ready"})
	st.DoneToday = 4
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}, Height: 30}), "2")
	ls := lines(m)
	if !strings.Contains(ls[1], "╭─ Tickets ─") || !strings.Contains(ls[1], "─ 7 open · 4 done today ─╮") {
		t.Errorf("the top border = %q, want the title Tickets and 7 open · 4 done today", ls[1])
	}
	want := "new 1  ready 2  planning 1  in_progress 1  in_review 1  awaiting 1"
	if !strings.Contains(ls[2], "│ "+want+" ") {
		t.Errorf("the first panel line = %q, want the counters %q", ls[2], want)
	}
}

func TestTheTicketsTableHasTheColumnsOfTheMockup(t *testing.T) {
	t.Parallel()
	m := ticketsScreen(t, tui.TicketRow{
		Ref: "gh:acme/service#214", Size: "S", Title: "Export audit log", State: "ready", Age: 10 * time.Minute,
	})
	var header string
	for _, l := range lines(m) {
		if strings.Contains(l, "TICKET") {
			header = l
		}
	}
	re := regexp.MustCompile(`TICKET +SZ +TITLE +STAGE +HOLD +AGE +\$`)
	if !re.MatchString(header) {
		t.Errorf("column titles = %q, want TICKET SZ TITLE STAGE HOLD AGE $", header)
	}
	row := regexp.MustCompile(`service#214 +S +Export audit log +\S+ ready +— +10m +0\.00`)
	if view := strings.Join(lines(m), "\n"); !row.MatchString(view) {
		t.Errorf("the view has no row %q:\n%s", row, view)
	}
}
