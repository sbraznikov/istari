package tui_test

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sbraznikov/istari/internal/tickets/journal"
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
			// Children are sorted within their parent.
			Children: []string{"gh:o/core#57", "gh:acme/service#211"},
		},
		tui.TicketRow{Ref: "gh:o/core#57", Title: "Add format to component", State: "in_progress", Age: 40 * time.Minute},
	)
	want := []string{"service#210", "service#211", "core#57", "service#198"}
	if got := tableRefs(m); !slices.Equal(got, want) {
		t.Errorf("table order = %v, want %v", got, want)
	}
	view := strings.Join(lines(m), "\n")
	for _, mark := range []string{"├ service#211", "└ core#57"} {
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

// lineOf returns the line of the view that holds text in the Tickets panel:
// before column 108.
func lineOf(t *testing.T, view, text string) string {
	t.Helper()
	for _, l := range strings.Split(view, "\n") {
		left := []rune(plain(l))
		if strings.Contains(string(left[:min(len(left), 108)]), text) {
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

func TestAnOpenDecisionCardIsTheHoldAndARefinerShowsNextToNew(t *testing.T) {
	t.Parallel()
	card := func(problem, status string) journal.Entry {
		return journal.Entry{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: problem, Status: status}}
	}
	view := strings.Join(lines(ticketsScreen(t,
		tui.TicketRow{Ref: "gh:acme/service#209", Title: "Rate limit", State: "planning", Hold: "needs_input",
			Journal: []journal.Entry{card("old", "proposed"), card("old", "chosen"), card("per tenant?", "proposed")}},
		tui.TicketRow{Ref: "gh:acme/service#208", Title: "Chosen", State: "planning", Hold: "needs_input",
			Journal: []journal.Entry{card("old", "proposed"), card("old", "chosen")}},
		tui.TicketRow{Ref: "gh:acme/service#215", Title: "make login faster", State: "new", Refining: true},
	)), "\n")
	for ref, want := range map[string]*regexp.Regexp{
		"service#209": regexp.MustCompile(` planning +◐ decision `),
		"service#208": regexp.MustCompile(` planning +◐ input `),
		"service#215": regexp.MustCompile(` new refining +— `),
	} {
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

// reportFormatRows are the tickets of docs/tui/tickets.png around service#211,
// with its journal.
func reportFormatRows() []tui.TicketRow {
	at := func(hh, mm int) time.Time { return time.Date(2026, 12, 1, hh, mm, 0, 0, time.UTC) }
	return []tui.TicketRow{
		{
			Ref: "gh:acme/service#210", Size: "L", Title: "New report format", State: "in_progress", Age: 2 * time.Hour,
			Children: []string{"gh:acme/service#211"},
		},
		{
			Ref: "gh:acme/service#211", Priority: "P1", Size: "M", Title: "Use new report format", State: "in_progress",
			Age: 35 * time.Minute, Spent: 4.10, Budget: 15, Needs: []string{"gh:o/core#57 soft"},
			WorkState: journal.WorkState{
				Stage: "in_progress", Branch: "istari/service-211/report-format",
				LastCheckpoint: "slice 2 green (a41c9e2)", Next: "slice 3 export v2",
			},
			Journal: []journal.Entry{
				{Kind: journal.Transition, At: at(21, 58), Actor: "system", Transition: &journal.TransitionEntry{From: "ready", To: "planning"}},
				{Kind: journal.Plan, At: at(22, 5), Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "Report v2.", Slices: []string{"a", "b", "c"}, Seams: []string{"x", "y"}}},
				{Kind: journal.Question, At: at(22, 20), Actor: "agent:implementer-1", ID: "q1", Text: "reverse format for v1?"},
				{Kind: journal.Answer, At: at(22, 25), Actor: "human:alex", ID: "q1", Text: "no"},
				{Kind: journal.Decision, At: at(22, 31), Actor: "agent:implementer-1", Decision: &journal.DecisionEntry{
					Problem: "v1 exporter", Options: []journal.Option{{Letter: "A", Gist: "drop v1"}, {Letter: "B", Gist: "keep v1 exporter"}},
					Status: "chosen", Chosen: "B", ChosenBy: "human:alex",
				}},
				{Kind: journal.Assumption, At: at(22, 40), Actor: "agent:implementer-1", Text: "cache size from config"},
				{Kind: journal.Checkpoint, At: at(22, 47), Actor: "agent:implementer-1", Checkpoint: &journal.CheckpointEntry{Done: "slice 2 green", Commit: "a41c9e2"}},
			},
		},
	}
}

// previewOf returns the right part of each line of the view: the preview
// panel, from column 108 on.
func previewOf(m tui.Model) []string {
	var out []string
	for _, l := range lines(m) {
		if r := []rune(l); len(r) > 108 {
			out = append(out, strings.TrimSpace(string(r[108:])))
		}
	}
	return out
}

func TestTheSelectedTicketsPreviewShowsItsLinksWorkStateAndJournalNewestFirst(t *testing.T) {
	t.Parallel()
	m := press(ticketsScreen(t, reportFormatRows()...), "j")
	preview := strings.Join(previewOf(m), "\n")
	want := []string{
		"service#211", "P1 · size M · $4.10 / $15",
		"Use new report format",
		"parent service#210 · needs core#57 soft",
		"branch istari/service-211/report-format",
		"WORK STATE",
		"Stage            in_progress",
		"Branch           istari/service-211/report-fo…", // cut at the panel's width
		"PR               —",
		"Last checkpoint  slice 2 green (a41c9e2)",
		"Open questions   —",
		"Next step        slice 3 export v2",
		"JOURNAL",
		"22:47 ● checkpoint slice 2 green · a41c9e2",
		"22:40 ● assumption cache size from config",
		"22:31 ● decision v1 exporter",
		"│ chosen B: keep v1 exporter · alex",
		"22:20 ● question reverse format for v1?",
		"│ answer: no · alex",
		"22:05 ● plan 3 slices · 2 seams",
		"21:58 ● ready → planning",
	}
	at := 0
	for _, w := range want {
		i := strings.Index(preview[at:], w)
		if i < 0 {
			t.Fatalf("the preview has no %q after the text before it:\n%s", w, preview)
		}
		at += i + len(w)
	}
}

func TestJAndKMoveTheSelectionFill(t *testing.T) {
	t.Parallel()
	theme := signalTheme()
	theme.Colors[tui.RoleSurface] = "#0000ff"
	st := billing()
	st.Tickets = reportFormatRows()
	m := press(newModel(t, tui.Options{Theme: theme, Profile: tui.ProfileTrueColor, Projects: []tui.Status{st}, Height: 30}), "2")
	const surface = "48;2;0;0;255"
	selected := func(m tui.Model) []bool {
		view := m.View()
		return []bool{
			strings.Contains(lineOf(t, view, "service#210 "), surface),
			strings.Contains(lineOf(t, view, "service#211 "), surface),
		}
	}
	steps := []struct {
		key  string
		want []bool
	}{
		{"", []bool{true, false}},
		{"j", []bool{false, true}},
		{"j", []bool{false, true}}, // the last row stays selected
		{"k", []bool{true, false}},
	}
	for _, s := range steps {
		if s.key != "" {
			m = press(m, s.key)
		}
		if got := selected(m); !slices.Equal(got, s.want) {
			t.Errorf("after %q the rows with the surface fill = %v, want %v", s.key, got, s.want)
		}
	}
}

func TestWithTheTerminalThemeTheSelectedRowAndTheKeyChipsKeepTheSurfaceFill(t *testing.T) {
	t.Parallel()
	th, _ := tui.Builtin("terminal")
	st := billing()
	st.Tickets = reportFormatRows()
	view := press(newModel(t, tui.Options{Theme: th, Profile: tui.Profile16, Projects: []tui.Status{st}, Height: 30}), "2").View()
	// 100 is the background of terminal color 8, the surface.
	hasSurface := func(line string) bool {
		for _, ps := range sgrParams(line) {
			if slices.Contains(ps, "100") {
				return true
			}
		}
		return false
	}
	if !hasSurface(lineOf(t, view, "service#210 ")) {
		t.Errorf("the selected row has no surface fill:\n%q", lineOf(t, view, "service#210 "))
	}
	lines := strings.Split(view, "\n")
	if footer := lines[len(lines)-1]; !hasSurface(footer) {
		t.Errorf("the key chips of the footer have no surface fill:\n%q", footer)
	}
}

// sortRows are three tickets that each sort order puts in another order.
func sortRows() []tui.TicketRow {
	return []tui.TicketRow{
		{Ref: "gh:acme/service#1", Title: "Urgent and new", Priority: "P0", State: "ready", Age: time.Minute, Spent: 1},
		{Ref: "gh:acme/service#2", Title: "Old", Priority: "P3", State: "in_review", Age: 9 * time.Hour, Spent: 2},
		{Ref: "gh:acme/core#3", Title: "Cache stampede", Priority: "P2", State: "in_progress", Age: time.Hour, Spent: 7},
	}
}

func TestSlashFiltersTheRowsByReferenceTitleOrStateAndEscapeClearsIt(t *testing.T) {
	t.Parallel()
	m := ticketsScreen(t, sortRows()...)
	cases := []struct {
		keys []string
		want []string
	}{
		{[]string{"/", "CACHE"}, []string{"core#3"}},
		{[]string{"/", "service"}, []string{"service#1", "service#2"}},
		{[]string{"/", "in_review"}, []string{"service#2"}},
		// q is text while the filter line is open, and esc clears it.
		{[]string{"/", "q", "esc"}, []string{"service#1", "core#3", "service#2"}},
	}
	for _, c := range cases {
		got := press(m, c.keys...)
		if refs := tableRefs(got); !slices.Equal(refs, c.want) {
			t.Errorf("after %q the rows = %v, want %v", c.keys, refs, c.want)
		}
	}
	if got := lines(press(m, "/", "cache"))[3]; !strings.Contains(got, "│ / cache") {
		t.Errorf("the line under the counters = %q, want the filter / cache", got)
	}
}

func TestSCyclesTheSortThroughPriorityAgeAndSpend(t *testing.T) {
	t.Parallel()
	m := ticketsScreen(t, sortRows()...)
	steps := []struct {
		title string
		want  []string
	}{
		{"╭─ Tickets ─", []string{"service#1", "core#3", "service#2"}},
		{"╭─ Tickets by age ─", []string{"service#2", "core#3", "service#1"}},
		{"╭─ Tickets by spend ─", []string{"core#3", "service#2", "service#1"}},
		{"╭─ Tickets ─", []string{"service#1", "core#3", "service#2"}},
	}
	for i, s := range steps {
		if i > 0 {
			m = press(m, "s")
		}
		if got := lines(m)[1]; !strings.Contains(got, s.title) {
			t.Errorf("after %d presses of s the top border = %q, want %q", i, got, s.title)
		}
		if got := tableRefs(m); !slices.Equal(got, s.want) {
			t.Errorf("after %d presses of s the rows = %v, want %v", i, got, s.want)
		}
	}
}

func TestUnderAHundredColumnsThePreviewIsHiddenAndEnterOpensItFullScreen(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Tickets = reportFormatRows()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}, Width: 99, Height: 30}), "2")
	has := func(m tui.Model, text string) bool { return strings.Contains(strings.Join(lines(m), "\n"), text) }
	// The body lines fill the width; the header and the footer are the
	// shell's.
	widths := func(m tui.Model) {
		t.Helper()
		ls := lines(m)
		for i, l := range ls[1 : len(ls)-1] {
			if w := len([]rune(l)); w != 99 {
				t.Errorf("line %d is %d columns wide, want 99: %q", i, w, l)
			}
		}
	}
	if !has(m, "TICKET") || has(m, "WORK STATE") {
		t.Errorf("at 99 columns the view has the table %v and the preview %v, want only the table", has(m, "TICKET"), has(m, "WORK STATE"))
	}
	widths(m)
	m = press(m, "enter")
	if has(m, "TICKET") || !has(m, "WORK STATE") || !has(m, "JOURNAL") {
		t.Errorf("after enter the view has the table %v and the preview %v, want only the preview", has(m, "TICKET"), has(m, "WORK STATE"))
	}
	widths(m)
	if m = press(m, "esc"); !has(m, "TICKET") || has(m, "WORK STATE") {
		t.Errorf("after esc the view has the table %v and the preview %v, want only the table", has(m, "TICKET"), has(m, "WORK STATE"))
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

func TestTheFillOfTheSelectedRowCoversTheInnerWidthOfThePanel(t *testing.T) {
	t.Parallel()
	var rows []tui.TicketRow
	for i := range 40 {
		rows = append(rows, tui.TicketRow{Ref: "gh:acme/service#" + strconv.Itoa(100+i), Title: "Row", State: "ready", Age: time.Hour})
	}
	st := billing()
	st.Tickets = rows
	m := press(newModel(t, tui.Options{Theme: fillTheme(), Profile: tui.ProfileTrueColor, Projects: []tui.Status{st}, Height: 30}), "2")
	cases := map[string]struct {
		keys []string
		bgs  map[string]string
	}{
		"the first row":                  {nil, map[string]string{"service#100": bgOfSurface, "service#101": bgOfScreen}},
		"a row after the table scrolled": {slices.Repeat([]string{"j"}, 30), map[string]string{"service#130": bgOfSurface, "service#129": bgOfScreen}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ls := strings.Split(press(m, c.keys...).View(), "\n")
			for ticket, want := range c.bgs {
				i := leftPanelLine(ls, ticket)
				if i < 0 {
					t.Fatalf("the table has no row %s", ticket)
				}
				if got := paddingBgs(t, ls[i]); got != [2]string{want, want} {
					t.Errorf("the padding of the row %q has the backgrounds %q, want %q", plain(ls[i]), got, want)
				}
			}
		})
	}
}

func TestRTAndXOnTheTicketsScreenResumeRetryAndCancelAfterY(t *testing.T) {
	t.Parallel()
	row := tui.TicketRow{Ref: "gh:acme/service#214", Title: "Export audit log", State: "in_progress", Hold: "attempts_exhausted"}
	cases := map[string]struct {
		question string
		action   tui.DecisionAction
	}{
		"r": {"resume service#214?", tui.DecisionResume},
		"t": {"retry the failed tasks of service#214?", tui.DecisionRetry},
		"x": {"cancel service#214?", tui.DecisionCancel},
	}
	for key, c := range cases {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			d := &decided{}
			m := press(ticketsActions(t, tui.Options{Decide: d.decide}, row), key)
			if got := footerOf(m); !strings.HasPrefix(got, c.question) {
				t.Fatalf("footer after %s = %q, want it to start with %q", key, got, c.question)
			}
			if press(m, "esc", "y"); len(d.got) != 0 {
				t.Fatalf("decisions after esc = %+v, want none", d.got)
			}
			press(m, "y")
			want := tui.Decision{Action: c.action, Item: tui.WaitingItem{Ticket: row.Ref, Title: row.Title}}
			if len(d.got) != 1 || d.got[0] != want {
				t.Errorf("decisions after y = %+v, want %+v", d.got, want)
			}
		})
	}
}

func TestARefusedTicketActionShowsTheReasonInTheFooter(t *testing.T) {
	t.Parallel()
	reason := errors.New("invalid_state: ticket gh:acme/service#214 is done")
	d := &decided{err: reason}
	m := press(ticketsActions(t, tui.Options{Decide: d.decide}, tui.TicketRow{Ref: "gh:acme/service#214", State: "ready"}), "enter", "x")
	next, command := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if command == nil {
		t.Fatal("confirmed cancel has no action command")
	}
	if got := footerOf(next.(tui.Model)); !strings.Contains(got, "pending") {
		t.Fatalf("footer before the API reply = %q, want pending", got)
	}
	next, _ = next.Update(command())
	m = next.(tui.Model)
	if got, want := footerOf(m), "✗ "+reason.Error(); !strings.HasPrefix(got, want) {
		t.Errorf("footer = %q, want it to start with %q", got, want)
	}
}

func TestOAndGOnTheTicketsScreenOpenTheTicketAndItsPullRequest(t *testing.T) {
	t.Parallel()
	row := tui.TicketRow{Ref: "gh:acme/service#214", State: "in_review", URL: "https://github.com/acme/service/issues/214",
		WorkState: journal.WorkState{PR: "https://github.com/acme/service/pull/231"}}
	for key, want := range map[string]string{"o": row.URL, "g": row.WorkState.PR} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			o := &opened{}
			press(ticketsActions(t, tui.Options{OpenURL: o.open}, row), key)
			if !slices.Equal(o.got, []string{want}) {
				t.Errorf("opened = %v, want %v", o.got, []string{want})
			}
		})
	}
}

// ticketsActions is the TUI on the Tickets tab with the options o and the
// open tickets rows.
func ticketsActions(t *testing.T, o tui.Options, rows ...tui.TicketRow) tui.Model {
	t.Helper()
	st := billing()
	st.Tickets = rows
	o.Profile, o.Projects, o.Height = tui.ProfileNoColor, []tui.Status{st}, 30
	return press(newModel(t, o), "2")
}

func TestPOnTheTicketsScreenPausesATicketAndUnpausesAPausedOneAfterY(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		row      tui.TicketRow
		question string
		action   tui.DecisionAction
	}{
		"a ticket without a hold": {tui.TicketRow{Ref: "gh:acme/service#214", Title: "Export audit log", State: "in_progress"}, "pause service#214?", tui.DecisionPause},
		"a paused ticket":         {tui.TicketRow{Ref: "gh:acme/service#214", Title: "Export audit log", State: "in_progress", Hold: "paused"}, "unpause service#214?", tui.DecisionResume},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := &decided{}
			m := press(ticketsActions(t, tui.Options{Decide: d.decide}, c.row), "p")
			if got := footerOf(m); !strings.HasPrefix(got, c.question) {
				t.Fatalf("footer after p = %q, want it to start with %q", got, c.question)
			}
			press(m, "y")
			want := tui.Decision{Action: c.action, Item: tui.WaitingItem{Ticket: c.row.Ref, Title: c.row.Title}}
			if len(d.got) != 1 || d.got[0] != want {
				t.Errorf("decisions after y = %+v, want %+v", d.got, want)
			}
		})
	}
}

func TestSortingAppliesToEveryLevelOfTheTicketTree(t *testing.T) {
	t.Parallel()
	m := ticketsScreen(t,
		tui.TicketRow{Ref: "gh:acme/service#1", State: "ready", Children: []string{"gh:acme/service#2", "gh:acme/service#3"}},
		tui.TicketRow{Ref: "gh:acme/service#2", State: "ready", Priority: "P2", Age: 3 * time.Hour, Spent: 9},
		tui.TicketRow{Ref: "gh:acme/service#3", State: "ready", Priority: "P0", Age: time.Hour, Spent: 2, Children: []string{"gh:acme/service#4", "gh:acme/service#5"}},
		tui.TicketRow{Ref: "gh:acme/service#4", State: "ready", Priority: "P2", Age: 4 * time.Hour, Spent: 3},
		tui.TicketRow{Ref: "gh:acme/service#5", State: "ready", Priority: "P1", Age: time.Hour, Spent: 8},
	)
	for _, want := range [][]string{
		{"service#1", "service#3", "service#5", "service#4", "service#2"},
		{"service#1", "service#2", "service#3", "service#4", "service#5"},
		{"service#1", "service#2", "service#3", "service#5", "service#4"},
		{"service#1", "service#3", "service#5", "service#4", "service#2"},
	} {
		if got := tableRefs(m); !slices.Equal(got, want) {
			t.Errorf("table order = %v, want %v", got, want)
		}
		m = press(m, "s")
	}
}

func TestTheTicketJournalWrapsLongWordsAndKeepsLineBreaks(t *testing.T) {
	t.Parallel()
	word := strings.Repeat("長слово🙂", 12)
	m := ticketsScreen(t, tui.TicketRow{Ref: "gh:acme/service#1", Title: "Journal", State: "ready", Journal: []journal.Entry{{Kind: journal.Comment, Text: "First paragraph\nSecond paragraph " + word + " journal end"}}})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 80})
	view := strings.Join(previewOf(next.(tui.Model)), "\n")
	if strings.Contains(view, "…") {
		t.Errorf("journal contains truncated text: %s", view)
	}
	var content strings.Builder
	for _, line := range strings.Split(view, "\n") {
		content.WriteString(strings.Join(strings.Fields(strings.Trim(line, "│ ")), ""))
	}
	if !strings.Contains(content.String(), "FirstparagraphSecondparagraph"+word+"journalend") {
		t.Errorf("journal lost text: %s", view)
	}
	for _, line := range lines(next.(tui.Model))[1:79] {
		if got := lipgloss.Width(line); got != 160 {
			t.Errorf("body width = %d, want 160", got)
		}
	}
	ls := strings.Split(view, "\n")
	if lineWith(ls, "First paragraph") == lineWith(ls, "Second paragraph") {
		t.Errorf("journal lost the line break: %s", view)
	}
}

func TestTheTicketPreviewScrollsWithoutChangingTheSelectedTicket(t *testing.T) {
	t.Parallel()
	for _, width := range []int{160, 90} {
		t.Run(strconv.Itoa(width), func(t *testing.T) {
			t.Parallel()
			var text []string
			for i := range 40 {
				text = append(text, "Journal line "+strconv.Itoa(i))
			}
			st := billing()
			st.Tickets = []tui.TicketRow{
				{Ref: "gh:acme/service#1", Title: "First ticket", State: "ready", Journal: []journal.Entry{{Kind: journal.Comment, Text: strings.Join(text, "\n")}}},
				{Ref: "gh:acme/service#2", Title: "Second ticket", State: "ready"},
			}
			m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}, Width: width, Height: 20}), "2", "enter")
			for range 20 {
				m = press(m, "ctrl+d")
			}
			if view := plain(m.View()); !strings.Contains(view, "Journal line 39") || !strings.Contains(view, "service#1") {
				t.Fatalf("scroll did not reach the journal end: %s", view)
			}
			next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 80})
			if view := plain(next.(tui.Model).View()); !strings.Contains(view, "WORK STATE") || !strings.Contains(view, "Journal line 39") {
				t.Errorf("resize did not clamp the preview: %s", view)
			}
			next, _ = next.Update(tea.WindowSizeMsg{Width: width, Height: 20})
			m = next.(tui.Model)
			for range 20 {
				m = press(m, "ctrl+u")
			}
			if view := plain(m.View()); !strings.Contains(view, "WORK STATE") {
				t.Errorf("scroll did not return to the start: %s", view)
			}
			m = press(m, "pgdown")
			if view := plain(m.View()); strings.Contains(view, "WORK STATE") {
				t.Errorf("page down did not scroll: %s", view)
			}
			m = press(m, "pgup")
			if view := plain(m.View()); !strings.Contains(view, "WORK STATE") {
				t.Errorf("page up did not return to the start: %s", view)
			}
			m = press(m, "ctrl+d", "ctrl+d")
			if width < 100 {
				m = press(m, "j", "k", "esc")
			}
			m = press(m, "j", "enter")
			if view := plain(m.View()); !strings.Contains(view, "Second ticket") || !strings.Contains(view, "WORK STATE") {
				t.Errorf("ticket change did not reset the preview: %s", view)
			}
		})
	}
}

func TestTheTicketJournalWrapsAnswersAndDecisionChoices(t *testing.T) {
	t.Parallel()
	answer, option := strings.Repeat("answer ", 20)+"answer end", strings.Repeat("option ", 20)+"option end"
	m := ticketsScreen(t, tui.TicketRow{Ref: "gh:acme/service#1", Title: "Journal", State: "ready", Journal: []journal.Entry{
		{Kind: journal.Question, ID: "q1", Text: "Question?"},
		{Kind: journal.Answer, ID: "q1", Actor: "human:alex", Text: answer},
		{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Choice", Chosen: "A", Options: []journal.Option{{Letter: "A", Gist: option}}}},
	}})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 80})
	view := strings.Join(previewOf(next.(tui.Model)), "\n")
	for _, end := range []string{"answer end", "option end"} {
		if !strings.Contains(view, end) {
			t.Errorf("journal lost %q: %s", end, view)
		}
	}
}

func TestAResizeFromTheFullScreenPreviewRestoresTableNavigation(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Tickets = []tui.TicketRow{{Ref: "gh:acme/service#1", Title: "First ticket", State: "ready"}, {Ref: "gh:acme/service#2", Title: "Second ticket", State: "ready"}}
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}, Width: 90, Height: 20}), "2", "enter")
	next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 20})
	view := strings.Join(previewOf(press(next.(tui.Model), "j")), "\n")
	if !strings.Contains(view, "Second ticket") {
		t.Errorf("wide table navigation did not select the next ticket: %s", view)
	}
}
