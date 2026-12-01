package tui_test

import (
	"regexp"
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
