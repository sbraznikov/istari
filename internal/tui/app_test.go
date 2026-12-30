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

func TestRunHistoryIsBuiltOnlyWhenTheOperatorOpensIt(t *testing.T) {
	t.Parallel()
	reads := 0
	m := newModel(t, tui.Options{Width: 100, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Retained history", State: "in_progress", RunHistory: func() []tui.TicketRun {
		reads++
		return []tui.TicketRun{{ID: "r_old", Profile: "implementer-1", State: "ended"}}
	}}}}}})
	_ = m.View()
	m = press(m, "enter")
	_ = m.View()
	next, _ := m.Update(tui.PollMsg{})
	m = next.(tui.Model)
	_ = m.View()
	if reads != 0 {
		t.Fatalf("history reads = %d, want zero before R", reads)
	}
	m = press(m, "R")
	if view := plain(m.View()); !strings.Contains(view, "r_old") {
		t.Fatalf("expanded history has no r_old: %s", view)
	}
	if reads == 0 {
		t.Fatal("expanded history did not read retained runs")
	}
}

func TestAnUnknownSpendShowsADash(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Spend = nil
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}})
	if got := lines(m)[0]; !strings.HasSuffix(got, "$—") {
		t.Errorf("header = %q, want it to end with the spend as $—", got)
	}
}

func TestAPollReplacesTheHeaderTicketsAndDecisions(t *testing.T) {
	t.Parallel()
	st := billing()
	st.OnHold, st.Spend = 7, &tui.Spend{Spent: 38.51}
	st.Waiting = []tui.WaitingItem{{Kind: tui.WaitingQuestion, Ticket: "gh:acme/service#900", Text: "New daemon question"}}
	st.Tickets = []tui.TicketRow{{Ref: "gh:acme/service#900", Title: "New daemon ticket", State: "planning"}}
	m := newModel(t, tui.Options{Height: 30, Poll: func() (tui.PollData, error) {
		return tui.PollData{Projects: []tui.Status{st}}, nil
	}})
	next, _ := m.Update(tui.PollMsg{})
	m = next.(tui.Model)
	for _, want := range []string{"0 blocked", "$38.51", "Needs you 1"} {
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
	next, _ := m.Update(tui.PollMsg{})
	m = next.(tui.Model)
	now = now.Add(time.Hour)
	failure = errors.New("connection refused")
	for range 2 {
		next, _ = m.Update(tui.PollMsg{})
		m = next.(tui.Model)
		for _, want := range []string{"daemon not available", "15:40:12", "$18.40", "0 blocked"} {
			if got := lines(m)[0]; !strings.Contains(got, want) {
				t.Errorf("header = %q, want %q", got, want)
			}
		}
	}
	failure = nil
	st.Spend, st.OnHold = &tui.Spend{Spent: 38.51}, 21
	next, _ = m.Update(tui.PollMsg{})
	m = next.(tui.Model)
	if got := lines(m)[0]; strings.Contains(got, "daemon not available") || !strings.Contains(got, "$38.51") || !strings.Contains(got, "0 blocked") {
		t.Errorf("header after connection = %q, want new data and no connection failure", got)
	}
}

func TestASpendWithoutADailyBudgetShowsNoBudgetAndNoMeter(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Spend = &tui.Spend{Spent: 3, Budget: 0} // daily_budget_usd 0: no cap (spec section 7.5)
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Projects: []tui.Status{st}})
	if got := lines(m)[0]; !strings.HasSuffix(got, "$3") {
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

func TestTheHeaderHasTheContentAndOrderOfTheBoardMockup(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor})
	got := lines(m)[0]
	previous := -1
	for _, want := range []string{"istari", "billing service · core", "Board · Needs you 6", "3/0 slots", "0 blocked", "0 done today", "$18.40 / $50 ━━━━──────"} {
		at := strings.Index(got, want)
		if at <= previous {
			t.Errorf("header = %q, want %q after position %d", got, want, previous)
		}
		previous = at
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
	for _, want := range []string{"0 blocked", "$18.40 / $50"} {
		if !strings.Contains(got, want) {
			t.Errorf("header = %q, want %q in it", got, want)
		}
	}
}

func TestANarrowHeaderShortensALongProjectName(t *testing.T) {
	t.Parallel()
	st := billing()
	st.Project, st.Repos, st.Spend = "billing-platform-and-payments-infrastructure", nil, nil
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Width: 100, Projects: []tui.Status{st}})
	got := lines(m)[0]
	if len([]rune(got)) > 100 || !strings.Contains(got, "billing") || !strings.Contains(got, "…") || !strings.Contains(got, "Needs you 6") {
		t.Errorf("header = %q, want shortened project and board counter within 100 columns", got)
	}
}

func TestTheFooterHasTheKeyHintsOfTheAgentsMockupAndHelpOnTheRight(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor})
	want := " ⏎  ticket   f  filter All   n  Needs You   s  sort priority   /  search   P  project"
	ls := lines(m)
	if got := ls[len(ls)-1]; !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "?  help") || len([]rune(got)) != 160 {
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
		next, command := m.Update(msg)
		if k == "y" && command != nil {
			next, _ = next.Update(command())
		}
		m = next.(tui.Model)
	}
	return m
}

func footerOf(m tui.Model) string {
	ls := lines(m)
	return ls[len(ls)-1]
}

func TestTheFormerTabKeysKeepTheTicketBoard(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor})
	before := m.View()
	for _, key := range []string{"2", "3", "1"} {
		m = press(m, key)
		if got := m.View(); got != before {
			t.Errorf("after %s the board changed:\n%s", key, plain(got))
		}
	}
}

func TestTheBoardKeepsItsControlsAfterUnusedDigitKeys(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor}), "3")
	before := lines(m)[0]
	m = press(m, "4")
	if got := lines(m)[0]; got != before {
		t.Errorf("after 4 the header =\n%q, want it unchanged\n%q", got, before)
	}
	if got, want := footerOf(m), " ⏎  ticket   f  filter All   n  Needs You"; !strings.HasPrefix(got, want) {
		t.Errorf("after 3 and 4 the footer = %q, want it to start with %q", got, want)
	}
}

func TestTheBoardCounterIsBoldWithoutColor(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileNoColor}), "3")
	header := strings.Split(m.View(), "\n")[0]
	m3 := regexp.MustCompile("\x1b\\[([0-9;]*)mBoard").FindStringSubmatch(header)
	if m3 == nil {
		t.Fatalf("the header has no styled Board counter:\n%q", header)
	}
	if ps := strings.Split(m3[1], ";"); !slices.Contains(ps, "1") {
		t.Errorf("the Board counter has the SGR %q, want bold (1)", m3[1])
	}
}

func TestTheNeedsYouCounterHasTheWarningColor(t *testing.T) {
	t.Parallel()
	m := press(newModel(t, tui.Options{Profile: tui.ProfileTrueColor}), "3")
	header := strings.Split(m.View(), "\n")[0]
	m3 := regexp.MustCompile("\x1b\\[([0-9;]*)mBoard").FindStringSubmatch(header)
	if m3 == nil {
		t.Fatalf("the header has no styled Board counter:\n%q", header)
	}
	// The warning role of istari-dark is #e6c36a.
	if !strings.Contains(m3[1], "38;2;230;195;105") {
		t.Errorf("the Board counter has the SGR %q, want the warning foreground 38;2;230;195;105", m3[1])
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
	for _, want := range []string{"Keys", "Board", "P", "switch project", "T", "next theme", "esc", "close help", "q", "quit", "Tab / Shift+Tab", "stop active run"} {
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
		"1": {"S     stop active run", "p     pause ticket", "l     full log", "o     tracker", "g     PR"},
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
