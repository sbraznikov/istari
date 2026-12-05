package tui_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/tui"
)

func TestRolesAreTheTwelveRolesOfTheSpec(t *testing.T) {
	t.Parallel()
	// Spec section 10.5, the table of color roles, in its order.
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

func TestTheIstariLightThemeKeepsItsPalette(t *testing.T) {
	t.Parallel()
	want := map[tui.Role]tui.Color{
		"bg": "#f6f7f9", "surface": "#e4e7ed", "border": "#c9ced8",
		"text": "#1f2329", "text_dim": "#5c6370", "accent": "#2f6fdb",
		"ok": "#2e8540", "warn": "#946200", "err": "#c62828",
		"review": "#7a4fd1", "info": "#0f7c76", "note": "#b35a00",
	}
	th, _ := tui.Builtin("istari-light")
	if !maps.Equal(th.Colors, want) {
		t.Errorf("istari-light = %v, want %v", th.Colors, want)
	}
}

func TestTheTerminalThemeUsesTheDefaultColorsAndTheSixteenTerminalColors(t *testing.T) {
	t.Parallel()
	th, _ := tui.Builtin("terminal")
	for _, r := range []tui.Role{"bg", "text"} {
		if th.Colors[r] != "default" {
			t.Errorf("terminal %s = %q, want default", r, th.Colors[r])
		}
	}
	sixteen := []tui.Color{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15"}
	for _, r := range tui.Roles() {
		if r == "bg" || r == "text" {
			continue
		}
		if !slices.Contains(sixteen, th.Colors[r]) {
			t.Errorf("terminal %s = %q, want a color 0-15", r, th.Colors[r])
		}
	}
}

func writeTheme(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".toml"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestACustomThemeThatExtendsABuiltinOneOverridesOnlyTheRolesItSets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTheme(t, dir, "mine", "extends = \"istari-dark\"\naccent = \"#ff00ff\"\nerr = 9\n")
	th, err := tui.LoadTheme(dir, "mine")
	if err != nil {
		t.Fatalf("LoadTheme: %v", err)
	}
	if th.Name != "mine" {
		t.Errorf("Name = %q, want mine", th.Name)
	}
	want := map[tui.Role]tui.Color{
		"bg": "#14161b", "surface": "#262b36", "border": "#303644",
		"text": "#d7dae0", "text_dim": "#8b93a1", "accent": "#ff00ff",
		"ok": "#8fd694", "warn": "#e6c36a", "err": "9",
		"review": "#c3a6ff", "info": "#7fd6d0", "note": "#f0a875",
	}
	if !maps.Equal(th.Colors, want) {
		t.Errorf("Colors = %v, want %v", th.Colors, want)
	}
	if dark, _ := tui.Builtin("istari-dark"); dark.Colors["accent"] != "#8ab4ff" {
		t.Errorf("istari-dark accent = %q after the load, want #8ab4ff", dark.Colors["accent"])
	}
}

func TestACustomThemeCanGiveARoleTheDefaultColor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTheme(t, dir, "mine", "extends = \"istari-dark\"\nbg = \"default\"\n")
	th, err := tui.LoadTheme(dir, "mine")
	if err != nil {
		t.Fatalf("LoadTheme: %v", err)
	}
	if th.Colors["bg"] != "default" {
		t.Errorf("bg = %q, want default", th.Colors["bg"])
	}
}

func TestLoadThemeReturnsABuiltinThemeByItsName(t *testing.T) {
	t.Parallel()
	th, err := tui.LoadTheme(t.TempDir(), "istari-light")
	if err != nil || th.Name != "istari-light" {
		t.Errorf("LoadTheme(istari-light) = %q, %v; want the built-in theme", th.Name, err)
	}
}

func TestABadCustomThemeIsRefused(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"unknown role":    "extends = \"terminal\"\nbackground = \"#000000\"\n",
		"bad color":       "extends = \"terminal\"\naccent = \"blue\"\n",
		"short hex":       "extends = \"terminal\"\naccent = \"#fff\"\n",
		"number too big":  "extends = \"terminal\"\naccent = 256\n",
		"default upper":   "extends = \"terminal\"\nbg = \"Default\"\n",
		"none":            "extends = \"terminal\"\nbg = \"none\"\n",
		"unknown extends": "extends = \"solarized\"\n",
		"missing roles":   "accent = \"#ffffff\"\n",
		"bad toml":        "accent = \n",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeTheme(t, dir, "bad", text)
			if _, err := tui.LoadTheme(dir, "bad"); err == nil {
				t.Errorf("LoadTheme of %q gave no error", text)
			}
		})
	}
}

func TestListThemesGivesTheBuiltinThenTheCustomThemesWithTheirLoadErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTheme(t, dir, "mine", "extends = \"terminal\"\naccent = 9\n")
	writeTheme(t, dir, "bad", "accent = \n")
	list, err := tui.ListThemes(dir)
	if err != nil {
		t.Fatalf("ListThemes: %v", err)
	}
	var got []string
	for _, l := range list {
		got = append(got, l.Theme.Name+" "+strconv.FormatBool(l.Custom)+" "+strconv.FormatBool(l.Err != nil))
	}
	want := []string{"terminal false false", "istari-dark false false", "istari-light false false", "bad true true", "mine true false"}
	if !slices.Equal(got, want) {
		t.Errorf("ListThemes = %v, want %v", got, want)
	}
	if mine := list[4].Theme; mine.Colors["accent"] != "9" {
		t.Errorf("mine accent = %q, want 9: the theme as it loads", mine.Colors["accent"])
	}
}

func TestLoadThemeOfAMissingFileIsAnError(t *testing.T) {
	t.Parallel()
	_, err := tui.LoadTheme(t.TempDir(), "nothing")
	if err == nil || !strings.Contains(err.Error(), "no theme nothing: give a built-in theme (terminal, istari-dark, istari-light) or write ") {
		t.Errorf("LoadTheme of a theme without a file = %v, want an error that names what to do", err)
	}
}
