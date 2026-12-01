package tui_test

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/tui"
)

// sgrRe matches a Select Graphic Rendition sequence: ESC [ params m.
var sgrRe = regexp.MustCompile("\x1b\\[([0-9;]*)m")

// plain removes the SGR sequences, so that only the text is left.
func plain(s string) string { return sgrRe.ReplaceAllString(s, "") }

// billing is the project of docs/tui/agents.png.
func billing() tui.Status {
	return tui.Status{Project: "billing", Repos: []string{"service", "core"}, Running: 3, OnHold: 2, Waiting: 6, Spent: 18.40, Budget: 50}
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
	want := " istari  billing service · core" + strings.Repeat(" ", 15) +
		" 1 Agents   2 Tickets   3 Events   4 Decisions 6 " + strings.Repeat(" ", 16) +
		"● 3 running  ◐ 2 on hold  $18.40 / $50 ━━━━──────"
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
