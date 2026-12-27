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

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tui"
)

// sgrRe matches a Select Graphic Rendition sequence: ESC [ params m.
var sgrRe = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// plain removes the SGR sequences, so that only the text is left.
func plain(s string) string { return sgrRe.ReplaceAllString(s, "") }

// billing is the project of docs/tui/agents.png.
func billing() tui.Status {
	return tui.Status{Project: "billing", Repos: []string{"service", "core"}, Running: 3, OnHold: 2, Waiting: waitingItems(), Spend: &tui.Spend{Spent: 18.40, Budget: 50}}
}

func TestAnUnknownSpendShowsADash(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Spend = nil
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}})
	if got := lines(m)[0]; !strings.HasSuffix(got, "◐ 2 on hold  $—") {
		t.Errorf("header = %q, want it to end with the spend as $—", got)
	}
}

func TestAPollReplacesTheHeaderTicketsAndDecisions(t *testing.T) {
	t.Parallel()
	st := billing()
	st.OnHold, st.Spend = 7, &tui.Spend{Spent: 38.51}
	st.Waiting = []tui.WaitingItem{{Kind: tui.WaitingQuestion, Ticket: "gh:acme/service#900", Text: "New daemon question"}}
	st.Tickets = []tui.TicketRow{{Ref: "gh:acme/service#900", Title: "New daemon ticket", State: "ready"}}
	m := newModel(t, tui.Options{Height: 30, Poll: func() (tui.PollData, error) {
		return tui.PollData{Projects: []tui.Status{st}}, nil
	}})
	next := updateWithCommand(m, tui.PollMsg{})
	m = next.(tui.Model)
	for _, want := range []string{"7 on hold", "$38.51", "Decisions 1"} {
		if got := lines(m)[0]; !strings.Contains(got, want) {
			t.Errorf("header = %q, want %q", got, want)
		}
	}
	if got := plain(press(m, "3").View()); !strings.Contains(got, "New daemon question") {
		t.Errorf("Decisions = %s, want the new question", got)
	}
	if got := plain(press(m, "2").View()); !strings.Contains(got, "New daemon ticket") {
		t.Errorf("Tickets = %s, want the new ticket", got)
	}
}

func TestALostConnectionShowsTheLastDataTimeUntilAPollSucceeds(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 11, 15, 40, 12, 0, time.UTC)
	st := billing()
	var failure error
	m := newModel(t, tui.Options{
		Clock: func() time.Time { return now },
		Poll: func() (tui.PollData, error) {
			return tui.PollData{Projects: []tui.Status{st}}, failure
		},
	})
	next := updateWithCommand(m, tui.PollMsg{})
	m = next.(tui.Model)
	now = now.Add(time.Hour)
	failure = errors.New("connection refused")
	for range 2 {
		next = updateWithCommand(m, tui.PollMsg{})
		m = next.(tui.Model)
		for _, want := range []string{"daemon not available", "15:40:12", "$18.40", "2 on hold"} {
			if got := lines(m)[0]; !strings.Contains(got, want) {
				t.Errorf("header = %q, want %q", got, want)
			}
		}
	}
	failure = nil
	st.Spend, st.OnHold = &tui.Spend{Spent: 38.51}, 21
	next = updateWithCommand(m, tui.PollMsg{})
	m = next.(tui.Model)
	if got := lines(m)[0]; strings.Contains(got, "daemon not available") || !strings.Contains(got, "$38.51") || !strings.Contains(got, "21 on hold") {
		t.Errorf("header after connection = %q, want new data and no connection failure", got)
	}
}

func TestASpendWithoutADailyBudgetShowsNoBudgetAndNoMeter(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Spend = &tui.Spend{Spent: 3, Budget: 0} // daily_budget_usd 0: no cap (spec section 7.5)
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}})
	if got := lines(m)[0]; !strings.HasSuffix(got, "◐ 2 on hold  $3") {
		t.Errorf("header = %q, want it to end with the spend $3, without a budget and a meter", got)
	}
}

func newModel(t *testing.T, o tui.Options) tui.Model {
	t.Helper()
	if o.Theme.Name == "" {
		o.Theme, _ = tui.Builtin("istari-dark")
	}
	if o.Projects == nil {
		o.Projects = []tui.Status{billing()}
	}
	if o.Width == 0 {
		o.Width = 160
	}
	if o.Height == 0 {
		o.Height = 5
	}
	return tui.New(o)
}

func lines(m tui.Model) []string { return strings.Split(plain(m.View()), "\n") }

func TestTheHeaderHasTheContentAndOrderOfTheAgentsMockup(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor})
	// docs/tui/agents.png: the istari chip, the project and its
	// repositories; the tabs; the counters, the spend and the budget meter
	// (18.40 of 50 is 37%: 4 of 10 cells).
	want := " istari  billing service · core" + strings.Repeat(" ", 21) +
		" 1 Agents   2 Tickets   3 Decisions 6 " + strings.Repeat(" ", 21) +
		"● 3 running  ◐ 2 on hold  $18.40 / $50 ━━━━──────"
	if got := lines(m)[0]; got != want {
		t.Errorf("header =\n%q, want\n%q", got, want)
	}
}

func TestANarrowHeaderKeepsTheCountersAndTheSpendInTheWidth(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Repos = []string{"billing-service-backend", "billing-component-library", "billing-infrastructure-config"}
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Width: 100, Projects: []tui.Status{st}})
	got := lines(m)[0]
	if w := len([]rune(got)); w > 100 {
		t.Errorf("header is %d cells wide, want at most 100: %q", w, got)
	}
	for _, want := range []string{"◐ 2 on hold", "$18.40 / $50"} {
		if !strings.Contains(got, want) {
			t.Errorf("header = %q, want %q in it", got, want)
		}
	}
}

func TestANarrowHeaderShortensALongProjectName(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Project, st.Repos, st.Spend = "billing-platform-and-payments", nil, nil
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Width: 100, Projects: []tui.Status{st}})
	// 100 cells: the tabs take 38, the counters 28 and the gap 2, so the
	// chip and its space take 9 and the project keeps 23 cells.
	want := " istari  billing-platform-and-p…  1 Agents   2 Tickets   3 Decisions 6  ● 3 running  ◐ 2 on hold  $—"
	if got := lines(m)[0]; got != want {
		t.Errorf("header =\n%q, want\n%q", got, want)
	}
}

func TestTheFooterHasTheKeyHintsOfTheAgentsMockupAndHelpOnTheRight(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor})
	want := " ⏎  ticket   l  full log   s  stop run   p  pause ticket   /  filter   P  project" +
		strings.Repeat(" ", 71) + " ?  help"
	ls := lines(m)
	if got := ls[len(ls)-1]; got != want {
		t.Errorf("footer =\n%q, want\n%q", got, want)
	}
}

func TestTheViewFillsTheHeightWithTheFooterOnTheLastLine(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 7})
	ls := lines(m)
	if len(ls) != 7 {
		t.Fatalf("the view has %d lines, want 7", len(ls))
	}
	for i, l := range ls {
		if len([]rune(l)) != 160 {
			t.Errorf("line %d is %d columns wide, want 160", i, len([]rune(l)))
		}
	}
}

// press sends keys to m: "esc", "enter", "up" and "down" are those keys,
// any other string its runes.
func press(m tui.Model, keys ...string) tui.Model {
	special := map[string]tea.KeyType{"esc": tea.KeyEsc, "enter": tea.KeyEnter, "up": tea.KeyUp, "down": tea.KeyDown, "ctrl+d": tea.KeyCtrlD, "ctrl+u": tea.KeyCtrlU, "pgdown": tea.KeyPgDown, "pgup": tea.KeyPgUp}
	for _, k := range keys {
		msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		if typ, ok := special[k]; ok {
			msg = tea.KeyMsg{Type: typ}
		}
		next := updateWithCommand(m, msg)
		m = next.(tui.Model)
	}
	return m
}

// updateWithCommand delivers the result of one API command. The periodic
// tick returned by the result is left to the Bubble Tea event loop.
func updateWithCommand(m tea.Model, msg tea.Msg) tea.Model {
	next, cmd := m.Update(msg)
	if cmd != nil {
		next, _ = next.Update(cmd())
	}
	return next
}

func footerOf(m tui.Model) string {
	ls := lines(m)
	return ls[len(ls)-1]
}

func TestTheDigitKeysSwitchTheTab(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor})
	// Each screen has the key hints of its mockup.
	cases := map[string]string{
		"2": " ⏎  open   r  resume   p  pause",
		"3": " a  approve   r  reject   g  PR",
		"1": " ⏎  ticket   l  full log",
	}
	for _, key := range []string{"2", "3", "1"} {
		m = press(m, key)
		if got := footerOf(m); !strings.HasPrefix(got, cases[key]) {
			t.Errorf("after %s the footer = %q, want it to start with %q", key, got, cases[key])
		}
	}
}

func TestThreeOpensDecisionsAndFourOpensNothing(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor}), "3")
	before := lines(m)[0]
	m = press(m, "4")
	if got := lines(m)[0]; got != before {
		t.Errorf("after 4 the header =\n%q, want it unchanged\n%q", got, before)
	}
	if got, want := footerOf(m), " a  approve   r  reject   g  PR"; !strings.HasPrefix(got, want) {
		t.Errorf("after 3 and 4 the footer = %q, want it to start with %q", got, want)
	}
}

func TestTheActiveTabIsBoldAndUnderlined(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor}), "3")
	header := strings.Split(m.View(), "\n")[0]
	// The label "Decisions" of the active tab comes as underlined, bold runes.
	m3 := regexp.MustCompile("\x1b\\[([0-9;]*)mD").FindStringSubmatch(header)
	if m3 == nil {
		t.Fatalf("the header has no styled Decisions tab:\n%q", header)
	}
	if ps := strings.Split(m3[1], ";"); !slices.Contains(ps, "1") || !slices.Contains(ps, "4") {
		t.Errorf("the Decisions tab has the SGR %q, want bold (1) and underline (4)", m3[1])
	}
}

func TestTheActiveTabHasTheAccentColor(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileTrueColor}), "3")
	header := strings.Split(m.View(), "\n")[0]
	m3 := regexp.MustCompile("\x1b\\[([0-9;]*)mD").FindStringSubmatch(header)
	if m3 == nil {
		t.Fatalf("the header has no styled Decisions tab:\n%q", header)
	}
	// accent of istari-dark is #8ab4ff; termenv shows it as 138;179;255
	// (see TestInTrueColorTheThemeColorsAreUsedAsTheyAre).
	if !strings.Contains(m3[1], "38;2;138;179;255") {
		t.Errorf("the Decisions tab has the SGR %q, want the accent foreground 38;2;138;179;255", m3[1])
	}
}

func TestPSwitchesToTheNextProjectAndBackToTheFirst(t *testing.T) {
	t.Parallel()
	other := tui.Status{Project: "website", Repos: []string{"web"}}
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{billing(), other}})
	for i, want := range []string{" istari  website web", " istari  billing service · core"} {
		m = press(m, "P")
		if got := lines(m)[0]; !strings.HasPrefix(got, want) {
			t.Errorf("after P number %d the header = %q, want it to start with %q", i+1, got, want)
		}
	}
}

func TestQuestionMarkOpensTheHelpAndEscapeClosesIt(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 20})
	closed := m.View()
	m = press(m, "?")
	help := strings.Join(lines(m), "\n")
	for _, want := range []string{"Keys", "1-3", "switch tab", "P", "switch project", "T", "next theme", "esc", "close help", "q", "quit", "stop run"} {
		if !strings.Contains(help, want) {
			t.Errorf("the help has no %q:\n%s", want, help)
		}
	}
	if got := press(m, "esc").View(); got != closed {
		t.Errorf("after esc the view =\n%s\nwant the view without help\n%s", plain(got), plain(closed))
	}
	if got := press(m, "?").View(); got != closed {
		t.Errorf("after a second ? the view =\n%s\nwant the view without help\n%s", plain(got), plain(closed))
	}
}

func TestTheHelpListsTheActionKeysOfEachScreen(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		"1": {"s     stop run", "p     pause ticket", "l     full log", "o     tracker", "g     PR"},
		"2": {"p     pause", "r     resume", "t     retry", "x     cancel", "o     tracker", "g     PR"},
		"3": {"o     tracker", "g     PR"},
	}
	for tab, want := range cases {
		t.Run(tab, func(t *testing.T) {
			t.Parallel()
			help := strings.Join(lines(press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 200}), tab, "?")), "\n")
			for _, w := range want {
				if !strings.Contains(help, w) {
					t.Errorf("the help of tab %s has no %q:\n%s", tab, w, help)
				}
			}
		})
	}
}

func TestTheReopenedHelpStartsAtTheTop(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Width: 120, Height: 24}), "?")
	top := m.View()
	for _, k := range []string{"j", "j", "j", "?", "?"} {
		m = press(m, k)
	}
	if got := m.View(); got != top {
		t.Errorf("the reopened help =\n%s\nwant its top\n%s", plain(got), plain(top))
	}
}

func TestAt24LinesTheHelpScrollsWithJAndK(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Width: 120, Height: 24}), "?")
	shows := func(m tui.Model, s string) bool { return strings.Contains(strings.Join(lines(m), "\n"), s) }
	if !shows(m, "Keys") || shows(m, "tickets and focus") {
		t.Fatalf("the open help does not start at the top:\n%s", plain(m.View()))
	}
	for range 100 {
		m = press(m, "j")
	}
	if shows(m, "Keys") || !shows(m, "tickets and focus") {
		t.Errorf("after j the help does not show its end:\n%s", plain(m.View()))
	}
	for range 100 {
		m = press(m, "k")
	}
	if !shows(m, "Keys") || shows(m, "tickets and focus") {
		t.Errorf("after k the help does not show its start:\n%s", plain(m.View()))
	}
}

func TestTheHelpShowsALegendOfStatesHoldsSymbolsAndColors(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor, Height: 200}), "?")
	help := strings.Join(lines(m), "\n")
	want := []string{"Legend", "●", "○", "◐", "·", "★", "stage bar", "lease bar"}
	for _, s := range core.States() {
		want = append(want, string(s)+" ", core.StateText(s))
	}
	for _, r := range core.HoldReasons() {
		want = append(want, r+" ", core.HoldText(r))
	}
	for _, role := range []string{"ok", "warn", "err", "review", "accent"} {
		want = append(want, role+" ")
	}
	for _, w := range want {
		if !strings.Contains(help, w) {
			t.Errorf("the help has no %q:\n%s", w, help)
		}
	}
}

func builtins(t *testing.T) []tui.Theme {
	t.Helper()
	var out []tui.Theme
	for _, name := range tui.BuiltinNames() {
		th, _ := tui.Builtin(name)
		out = append(out, th)
	}
	return out
}

func TestTSelectsTheNextThemeChangesOnlyColorsAndSavesTheChoice(t *testing.T) {
	t.Parallel()
	var saved []string
	m := newModel(t, tui.Options{
		Themes:    builtins(t),
		SaveTheme: func(name string) error { saved = append(saved, name); return nil },
	})
	before := m.View()
	m = press(m, "T")
	after := m.View()
	if after == before {
		t.Error("after T the view has the same colors")
	}
	if plain(after) != plain(before) {
		t.Errorf("after T the text =\n%s\nwant the same text as before\n%s", plain(after), plain(before))
	}
	press(m, "T")
	if want := []string{"istari-light", "terminal"}; !slices.Equal(saved, want) {
		t.Errorf("saved themes = %v, want %v", saved, want)
	}
}

func TestATThemeThatCannotBeSavedIsShownAsAFailure(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{
		Profile:   tui.ProfileNoColor,
		Themes:    builtins(t),
		SaveTheme: func(string) error { return errors.New("config is read-only") },
	})
	m = press(m, "T")
	if got := lines(m)[1]; !strings.Contains(got, "✗ theme istari-light not saved: config is read-only") {
		t.Errorf("the line under the header = %q, want the save failure", got)
	}
}

// sgrParams returns the parameters of all SGR sequences in s, split at ";".
func sgrParams(s string) [][]string {
	var out [][]string
	for _, m := range sgrRe.FindAllStringSubmatch(s, -1) {
		out = append(out, strings.Split(m[1], ";"))
	}
	return out
}

// isColorParam reports whether an SGR parameter sets a foreground or
// background color: 30-38, 40-48, 90-97, 100-107.
func isColorParam(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && (n >= 30 && n <= 38 || n >= 40 && n <= 48 || n >= 90 && n <= 97 || n >= 100 && n <= 107)
}

func TestWithoutColorsTheViewHasNoColorSequencesButKeepsBoldAndDimming(t *testing.T) {
	t.Parallel()
	view := newModel(t, tui.Options{Profile: tui.ProfileNoColor}).View()
	var bold, faint bool
	for _, ps := range sgrParams(view) {
		if isColorParam(ps[0]) {
			t.Fatalf("the view has the color sequence %q", strings.Join(ps, ";"))
		}
		bold = bold || slices.Contains(ps, "1")
		faint = faint || slices.Contains(ps, "2")
	}
	if !bold || !faint {
		t.Errorf("bold = %v, dimmed = %v; want both", bold, faint)
	}
}

func TestInTrueColorTheThemeColorsAreUsedAsTheyAre(t *testing.T) {
	t.Parallel()
	view := newModel(t, tui.Options{Profile: tui.ProfileTrueColor}).View()
	// The screen background is bg #14161b: red 20, green 22, blue 27.
	// termenv truncates a channel it converts to float and back, so some
	// colors show 1 lower (#8ab4ff as 138;179;255); this one does not.
	if !strings.Contains(view, "48;2;20;22;27m") {
		t.Errorf("the view has no screen background 48;2;20;22;27:\n%q", view)
	}
}

func TestIn256ColorsTheThemeColorsAreMappedToAColorNumber(t *testing.T) {
	t.Parallel()
	view := newModel(t, tui.Options{Profile: tui.Profile256}).View()
	if strings.Contains(view, "8;2;") {
		t.Errorf("the view has an RGB color in 256 colors:\n%q", view)
	}
	if !strings.Contains(view, "38;5;") || !strings.Contains(view, "48;5;") {
		t.Errorf("the view has no 256-color sequences:\n%q", view)
	}
}

func TestTheTerminalThemeSetsNoColorForTheScreenBackgroundAndThePrimaryText(t *testing.T) {
	t.Parallel()
	th, _ := tui.Builtin("terminal")
	view := newModel(t, tui.Options{Theme: th, Profile: tui.Profile16}).View()
	for _, ps := range sgrParams(view) {
		// 40 is the background of terminal color 0, 37 the foreground of
		// terminal color 7.
		if slices.Contains(ps, "40") || slices.Contains(ps, "37") {
			t.Fatalf("the view has the color sequence %q", strings.Join(ps, ";"))
		}
	}
}

func TestIn16ColorsTheThemeColorsAreMappedToTheSixteenColors(t *testing.T) {
	t.Parallel()
	view := newModel(t, tui.Options{Profile: tui.Profile16}).View()
	colors := 0
	for _, ps := range sgrParams(view) {
		for _, p := range ps {
			if p == "38" || p == "48" {
				t.Fatalf("the view has an extended color %q in 16 colors", strings.Join(ps, ";"))
			}
			if isColorParam(p) {
				colors++
			}
		}
	}
	if colors == 0 {
		t.Error("the view has no 16-color sequences")
	}
}
