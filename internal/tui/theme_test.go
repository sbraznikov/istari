package tui_test

import (
	"slices"
	"testing"

	"github.com/sbraznikov/istari/internal/tui"
)

func TestRolesAreTheTwelveRolesOfTheSpec(t *testing.T) {
	t.Parallel()
	// Spec section 10.6, the table of color roles, in its order.
	want := []tui.Role{"bg", "surface", "border", "text", "text_dim", "accent", "ok", "warn", "err", "review", "info", "note"}
	if got := tui.Roles(); !slices.Equal(got, want) {
		t.Errorf("Roles() = %v, want %v", got, want)
	}
}

func TestEachBuiltinThemeSetsAllTwelveRoles(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"terminal", "istari-dark", "istari-light"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			th, ok := tui.Builtin(name)
			if !ok {
				t.Fatalf("Builtin(%q) found no theme", name)
			}
			for _, r := range tui.Roles() {
				if th.Colors[r] == "" {
					t.Errorf("theme %s: role %s has no color", name, r)
				}
			}
		})
	}
}

func TestTheIstariDarkThemeHasThePaletteOfTheMockups(t *testing.T) {
	t.Parallel()
	// The values come from docs/tui/mockups.html.
	want := map[tui.Role]tui.Color{
		"bg": "#14161b", "surface": "#262b36", "border": "#303644",
		"text": "#d7dae0", "text_dim": "#8b93a1", "accent": "#8ab4ff",
		"ok": "#8fd694", "warn": "#e6c36a", "err": "#f08a8a",
		"review": "#c3a6ff", "info": "#7fd6d0", "note": "#f0a875",
	}
	th, _ := tui.Builtin("istari-dark")
	for r, c := range want {
		if th.Colors[r] != c {
			t.Errorf("istari-dark %s = %q, want %q", r, th.Colors[r], c)
		}
	}
}

func TestTheTerminalThemeUsesOnlyTheSixteenTerminalColors(t *testing.T) {
	t.Parallel()
	th, _ := tui.Builtin("terminal")
	sixteen := []tui.Color{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15"}
	for _, r := range tui.Roles() {
		if !slices.Contains(sixteen, th.Colors[r]) {
			t.Errorf("terminal %s = %q, want a color 0-15", r, th.Colors[r])
		}
	}
}
